package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	jsonv2 "encoding/json/v2"
	"encoding/pem"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"go.uber.org/goleak"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type staticEnv map[string]string

func (e staticEnv) LookupEnv(key string) (string, bool) {
	v, ok := e[key]
	return v, ok
}

func (e staticEnv) Environ() []string {
	out := make([]string, 0, len(e))
	for k, v := range e {
		out = append(out, k+"="+v)
	}
	return out
}

func TestRunProcess_HelpVersionAndInvalidArgs(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("help", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runProcess([]string{"--help"}, strings.NewReader(""), &out, &errBuf)
		if code != exitCodeOK {
			t.Fatalf("exit code = %d, want 0 (stderr=%s)", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "serve") {
			t.Fatalf("help output missing serve command: %q", out.String())
		}
	})

	t.Run("serve-help", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runProcess([]string{"serve", "--help"}, strings.NewReader(""), &out, &errBuf)
		if code != exitCodeOK {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out.String(), "--rpc-listen-port") {
			t.Fatalf("serve help missing flag documentation: %q", out.String())
		}
	})

	t.Run("version", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runProcess([]string{"--version"}, strings.NewReader(""), &out, &errBuf)
		if code != exitCodeOK {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out.String(), "kakera ") {
			t.Fatalf("unexpected version output: %q", out.String())
		}
	})

	t.Run("invalid-args-redacts-secret", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runProcess([]string{"serve", "---rpc-secret=TopSecretCLI99"}, strings.NewReader(""), &out, &errBuf)
		if code != exitCodeUsage {
			t.Fatalf("exit code = %d, want %d", code, exitCodeUsage)
		}
		if strings.Contains(errBuf.String(), "TopSecretCLI99") {
			t.Fatalf("stderr leaked secret: %q", errBuf.String())
		}
	})
}

func TestRunProcess_FullServeLifecycleHealthzAndJSONRPC(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	tmpDir := filepath.Join(root, "tmp")
	stateDir := filepath.Join(root, "state")
	logFile := filepath.Join(root, "logs", "kakera.log")
	cfgPath := filepath.Join(root, "kakera.yaml")

	yamlContent := "server:\n  listen_addr: 127.0.0.1\n  listen_port: 6899\n  rpc_secret: yaml-secret-ignored\nlog:\n  level: info\n  format: json\n"
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	const cliSecret = "WireLifecycleSecret-42"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	var stdout, stderr lockedBuffer
	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", dlDir,
		"--temp-dir", tmpDir,
		"--state-dir", stateDir,
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
		"--rpc-secret", cliSecret,
		"--log-level", "info",
		"--log-format", "json",
		"--log-file", logFile,
		"--max-concurrent-downloads", "3",
		"--rpc-allow-origin-all=true",
	}

	var exitCode int
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			exitCode = runProcessWithContext(ctx, args, strings.NewReader(""), &stdout, &stderr, staticEnv{}, &serveHooks{
				onReady: func(addr string) { readyCh <- addr },
			})
			return nil
		}); gErr != nil {
			return gErr
		}
		return n.Go(func(context.Context) error {
			defer cancel()
			select {
			case addr := <-readyCh:
				verifyServeLiveEndpoints(t, addr, cliSecret)
			case <-time.After(10 * time.Second):
				t.Errorf("timed out waiting for kakera serve readiness (stderr=%s)", stderr.String())
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	if exitCode != exitCodeOK {
		t.Fatalf("serve exit code = %d, want 0 (stderr=%s)", exitCode, stderr.String())
	}

	if strings.Contains(stderr.String(), cliSecret) || strings.Contains(stderr.String(), "yaml-secret-ignored") {
		t.Fatalf("stderr leaked RPC secret: %s", stderr.String())
	}
	logBytes, readErr := os.ReadFile(logFile)
	if readErr != nil {
		t.Fatalf("read log file %s: %v", logFile, readErr)
	}
	if !strings.Contains(string(logBytes), "kakera listening") || !strings.Contains(string(logBytes), "kakera stopped") {
		t.Fatalf("rotating log file missing lifecycle records: %s", string(logBytes))
	}
	if strings.Contains(string(logBytes), cliSecret) {
		t.Fatalf("log file leaked RPC secret: %s", string(logBytes))
	}
}

func verifyServeLiveEndpoints(t *testing.T, addr, secretToken string) {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
		t.Fatalf("GET /healthz = %d %s", resp.StatusCode, string(body))
	}

	unauthResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":[]}`)
	if !strings.Contains(unauthResp, `"Unauthorized"`) {
		t.Fatalf("expected Unauthorized response, got %s", unauthResp)
	}

	verResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"2","method":"aria2.getVersion","params":["token:`+secretToken+`"]}`)
	var verEnv struct {
		Result struct {
			Version         string   `json:"version"`
			EnabledFeatures []string `json:"enabledFeatures"`
		} `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(verResp), &verEnv); err != nil {
		t.Fatalf("unmarshal getVersion: %v (body=%s)", err, verResp)
	}
	if !strings.HasPrefix(verEnv.Result.Version, "1.37.0-Kakera") || len(verEnv.Result.EnabledFeatures) == 0 {
		t.Fatalf("unexpected getVersion result: %+v", verEnv.Result)
	}

	optResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"3","method":"aria2.getGlobalOption","params":["token:`+secretToken+`"]}`)
	var optEnv struct {
		Result map[string]string `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(optResp), &optEnv); err != nil {
		t.Fatalf("unmarshal getGlobalOption: %v (body=%s)", err, optResp)
	}
	if optEnv.Result["max-concurrent-downloads"] != "3" {
		t.Fatalf("max-concurrent-downloads = %q, want 3", optEnv.Result["max-concurrent-downloads"])
	}
}

func postWireRPC(t *testing.T, client *http.Client, addr, payload string) string {
	t.Helper()
	resp, err := client.Post("http://"+addr+"/jsonrpc", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /jsonrpc: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /jsonrpc body: %v", err)
	}
	return string(data)
}

func TestRunProcess_PartialStartupRollbackAndFailClosedTLS(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("missing-tls-files-fail-closed-and-roll-back", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := filepath.Join(root, "tls.yaml")
		yamlDoc := "server:\n  tls_cert: " + filepath.Join(root, "missing-cert.pem") + "\n  tls_key: " + filepath.Join(root, "missing-key.pem") + "\n"
		if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
			t.Fatalf("write tls yaml: %v", err)
		}
		var out, errBuf bytes.Buffer
		code := runProcessWithContext(context.Background(), []string{
			"serve", "--config", cfgPath, "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
			"--rpc-listen-addr", "127.0.0.1", "--rpc-listen-port", "0",
		}, strings.NewReader(""), &out, &errBuf, staticEnv{}, nil)
		if code != exitCodeError {
			t.Fatalf("exit code = %d, want %d", code, exitCodeError)
		}
		if !strings.Contains(errBuf.String(), "tls_cert") {
			t.Fatalf("expected tls_cert failure message, got %q", errBuf.String())
		}
	})

	t.Run("listen-bind-failure-rolls-back-cleanly", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve busy port: %v", err)
		}
		defer func() { _ = ln.Close() }()
		_, portStr, err := net.SplitHostPort(ln.Addr().String())
		if err != nil {
			t.Fatalf("SplitHostPort: %v", err)
		}
		if _, err := strconv.Atoi(portStr); err != nil {
			t.Fatalf("parse port: %v", err)
		}

		root := t.TempDir()
		var out, errBuf bytes.Buffer
		code := runProcessWithContext(context.Background(), []string{
			"serve",
			"--dir", filepath.Join(root, "dl"),
			"--state-dir", filepath.Join(root, "state"),
			"--rpc-listen-addr", "127.0.0.1",
			"--rpc-listen-port", portStr,
		}, strings.NewReader(""), &out, &errBuf, staticEnv{}, nil)
		if code != exitCodeError {
			t.Fatalf("exit code = %d, want %d", code, exitCodeError)
		}
		if !strings.Contains(errBuf.String(), "startup failed") {
			t.Fatalf("expected startup failed message, got %q", errBuf.String())
		}
	})
}

func TestFormatListenAddrAndDuplicatePolicy(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 6800, "127.0.0.1:6800"},
		{"0.0.0.0", 0, "0.0.0.0:0"},
		{"::1", 6800, "[::1]:6800"},
		{"[::1]", 0, "[::1]:0"},
		{"localhost", 6801, "localhost:6801"},
	}
	for _, tc := range cases {
		if got := formatListenAddr(tc.host, tc.port); got != tc.want {
			t.Errorf("formatListenAddr(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}

	if _, err := parseDuplicatePolicy("invalid"); err == nil {
		t.Fatal("parseDuplicatePolicy(invalid) must fail closed")
	}
}

func runServeTestSession(t *testing.T, args []string, env staticEnv, check func(addr string)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	var stdout, stderr lockedBuffer
	var exitCode int

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			exitCode = runProcessWithContext(ctx, args, strings.NewReader(""), &stdout, &stderr, env, &serveHooks{
				onReady: func(addr string) { readyCh <- addr },
			})
			return nil
		}); gErr != nil {
			return gErr
		}
		return n.Go(func(context.Context) error {
			defer cancel()
			select {
			case addr := <-readyCh:
				check(addr)
			case <-time.After(10 * time.Second):
				t.Errorf("timed out waiting for kakera serve readiness (stderr=%s)", stderr.String())
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	if exitCode != exitCodeOK {
		t.Fatalf("serve exit code = %d, want 0 (stderr=%s)", exitCode, stderr.String())
	}
}

func TestRunProcess_RelativeDirsNormalizedEndToEnd(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	workDir := t.TempDir()
	t.Chdir(workDir)

	payload := []byte("relative-dir-download-payload-bytes")
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "sample.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	t.Cleanup(fileSrv.Close)

	wantDir, err := filepath.Abs("./rel-dl")
	if err != nil {
		t.Fatalf("filepath.Abs(rel-dl): %v", err)
	}
	wantTempDir, err := filepath.Abs("./rel-tmp")
	if err != nil {
		t.Fatalf("filepath.Abs(rel-tmp): %v", err)
	}

	args := []string{
		"serve",
		"--dir", "./rel-dl",
		"--temp-dir", "./rel-tmp",
		"--state-dir", "./rel-state",
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		optResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"1","method":"aria2.getGlobalOption","params":[]}`)
		var optEnv struct {
			Result map[string]string `json:"result"`
		}
		if err := jsonv2.Unmarshal([]byte(optResp), &optEnv); err != nil {
			t.Fatalf("unmarshal getGlobalOption: %v (body=%s)", err, optResp)
		}
		if optEnv.Result["dir"] != wantDir {
			t.Fatalf("getGlobalOption.dir = %q, want canonical %q", optEnv.Result["dir"], wantDir)
		}
		if optEnv.Result["temp-dir"] != wantTempDir {
			t.Fatalf("getGlobalOption.temp-dir = %q, want canonical %q", optEnv.Result["temp-dir"], wantTempDir)
		}

		addReq := `{"jsonrpc":"2.0","id":"2","method":"aria2.addUri","params":[["` + fileSrv.URL + `/sample.bin"],{"out":"sample.bin"}]}`
		addResp := postWireRPC(t, client, addr, addReq)
		var addEnv struct {
			Result string         `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if err := jsonv2.Unmarshal([]byte(addResp), &addEnv); err != nil || addEnv.Error != nil || len(addEnv.Result) != 16 {
			t.Fatalf("addUri with relative --dir failed: resp=%s err=%v", addResp, err)
		}

		waitWireTaskComplete(t, client, addr, addEnv.Result)
	})

	got, readErr := os.ReadFile(filepath.Join(wantDir, "sample.bin"))
	if readErr != nil {
		t.Fatalf("read downloaded file: %v", readErr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded payload mismatch: got %q, want %q", string(got), string(payload))
	}
}

func waitWireTaskComplete(t *testing.T, client *http.Client, addr, gid string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"st","method":"aria2.tellStatus","params":["`+gid+`"]}`)
		var env struct {
			Result map[string]any `json:"result"`
		}
		if err := jsonv2.Unmarshal([]byte(resp), &env); err != nil {
			t.Fatalf("unmarshal tellStatus: %v", err)
		}
		switch env.Result["status"] {
		case "complete":
			return
		case "error":
			t.Fatalf("task failed: %+v", env.Result)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s to complete", gid)
}

func TestRunProcess_RPCTLSHttpsAndWSS(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	certPath, keyPath, pool := writeTestSelfSignedTLSFiles(t, root)
	cfgPath := filepath.Join(root, "tls-serve.yaml")
	const rpcSecret = "tls-wire-secret-77"
	yamlDoc := "server:\n" +
		"  listen_addr: 127.0.0.1\n" +
		"  listen_port: 0\n" +
		"  rpc_secret: " + rpcSecret + "\n" +
		"  tls_cert: " + strconv.Quote(certPath) + "\n" +
		"  tls_key: " + strconv.Quote(keyPath) + "\n"
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write tls yaml: %v", err)
	}

	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tlsCfg := &tls.Config{
			RootCAs:    pool,
			ServerName: "127.0.0.1",
			MinVersion: tls.VersionTLS12,
		}
		tr := &http.Transport{TLSClientConfig: tlsCfg}
		defer tr.CloseIdleConnections()
		httpsClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		reqBody := `{"jsonrpc":"2.0","id":"https-1","method":"aria2.getVersion","params":["token:` + rpcSecret + `"]}`
		resp, err := httpsClient.Post("https://"+addr+"/jsonrpc", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatalf("HTTPS POST /jsonrpc: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "1.37.0-Kakera") {
			t.Fatalf("HTTPS POST /jsonrpc = %d %s", resp.StatusCode, string(body))
		}

		ws := dialTestWSTLS(t, addr, "/jsonrpc", "https://ariang.local", tlsCfg)
		wsReq := `{"jsonrpc":"2.0","id":"wss-1","method":"aria2.getVersion","params":["token:` + rpcSecret + `"]}`
		if err := ws.SendText([]byte(wsReq)); err != nil {
			_ = ws.Close()
			t.Fatalf("WSS SendText: %v", err)
		}
		wsResp, err := ws.ReadText(5 * time.Second)
		_ = ws.Close()
		if err != nil {
			t.Fatalf("WSS ReadText: %v", err)
		}
		if !strings.Contains(string(wsResp), "1.37.0-Kakera") {
			t.Fatalf("WSS getVersion response = %s", string(wsResp))
		}

		plainTr := &http.Transport{}
		defer plainTr.CloseIdleConnections()
		plainClient := &http.Client{Transport: plainTr, Timeout: 3 * time.Second}
		plainResp, plainErr := plainClient.Post("http://"+addr+"/jsonrpc", "application/json", strings.NewReader(reqBody))
		if plainErr == nil {
			_ = plainResp.Body.Close()
			if plainResp.StatusCode == http.StatusOK {
				t.Fatal("plaintext HTTP POST unexpectedly returned 200 OK against TLS listener")
			}
		}
	})
}

func writeTestSelfSignedTLSFiles(t *testing.T, dir string) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kakera-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalECPrivateKey: %v", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert.pem: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key.pem: %v", err)
	}

	pool = x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to parse generated self-signed cert")
	}
	return certPath, keyPath, pool
}

func TestRunProcess_CORSDisabledAndCrossOriginWSRejected(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	args := []string{
		"serve",
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
		"--rpc-allow-origin-all=false",
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		postResp, err := client.Post("http://"+addr+"/jsonrpc", "application/json",
			strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":[]}`))
		if err != nil {
			t.Fatalf("POST /jsonrpc: %v", err)
		}
		_, _ = io.ReadAll(postResp.Body)
		_ = postResp.Body.Close()
		if got := postResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("POST Access-Control-Allow-Origin = %q, want empty when CORS disabled", got)
		}

		optReq, err := http.NewRequestWithContext(context.Background(), http.MethodOptions, "http://"+addr+"/jsonrpc", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequest(OPTIONS): %v", err)
		}
		optResp, err := client.Do(optReq)
		if err != nil {
			t.Fatalf("OPTIONS /jsonrpc: %v", err)
		}
		_ = optResp.Body.Close()
		if optResp.StatusCode != http.StatusNoContent {
			t.Fatalf("OPTIONS status = %d, want 204", optResp.StatusCode)
		}
		for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
			if got := optResp.Header.Get(h); got != "" {
				t.Errorf("OPTIONS header %s = %q, want empty when CORS disabled", h, got)
			}
		}

		if conn, status, wsErr := tryDialTestWS(addr, "/jsonrpc", "https://evil.example", nil); wsErr == nil {
			_ = conn.Close()
			t.Fatal("cross-origin WebSocket upgrade unexpectedly succeeded when --rpc-allow-origin-all=false")
		} else if status != http.StatusForbidden {
			t.Fatalf("cross-origin WebSocket status = %d, want 403 (err=%v)", status, wsErr)
		}

		sameConn, status, wsErr := tryDialTestWS(addr, "/jsonrpc", "http://"+addr, nil)
		if wsErr != nil {
			t.Fatalf("same-origin WebSocket upgrade failed (status=%d): %v", status, wsErr)
		}
		if err := sameConn.SendText([]byte(`{"jsonrpc":"2.0","id":"ws-same","method":"aria2.getVersion","params":[]}`)); err != nil {
			_ = sameConn.Close()
			t.Fatalf("same-origin WS SendText: %v", err)
		}
		wsBody, err := sameConn.ReadText(5 * time.Second)
		_ = sameConn.Close()
		if err != nil || !strings.Contains(string(wsBody), "1.37.0-Kakera") {
			t.Fatalf("same-origin WS response = (%q, %v)", string(wsBody), err)
		}
	})
}

func TestBuildReadOnlyGlobalOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("nil-config", func(t *testing.T) {
		if got := buildReadOnlyGlobalOptions(nil); got != nil {
			t.Fatalf("buildReadOnlyGlobalOptions(nil) = %v, want nil", got)
		}
	})

	t.Run("bt-enabled-all-8-keys-zero-secret-leak", func(t *testing.T) {
		cfg := config.DefaultConfig()

		cfg.Server.RPCSecret = secret.New("SuperSecretRPC-123")
		cfg.Proxy.Target = ports.ProxyTarget{
			Kind:     ports.ProxyKindHTTP,
			Address:  "proxy.internal:8080",
			Username: "proxyuser",
			Password: secret.New("SuperSecretProxyPass-456"),
		}
		cfg.Proxy.NoProxy = []string{"localhost", "127.0.0.1", ".internal.lan"}
		cfg.ExtProto.S3.SecretAccessKey = secret.New("SuperSecretS3-789")
		cfg.ExtProto.SFTP.Password = secret.New("SuperSecretSFTP-000")

		cfg.BT.Enabled = true
		cfg.BT.ListenPort = 51413
		cfg.BT.EnableDHT = true
		cfg.BT.EnablePEX = false
		cfg.BT.EnableLPD = true
		cfg.BT.PeerIDPrefix = "-KK9999-"
		cfg.BT.UserAgent = "Kakera-Test/2.0"
		cfg.Log.Level = "debug"

		got := buildReadOnlyGlobalOptions(cfg)
		want := map[string]string{
			"listen-port":          "51413",
			"enable-dht":           "true",
			"enable-peer-exchange": "false",
			"bt-enable-lpd":        "true",
			"peer-id-prefix":       "-KK9999-",
			"peer-agent":           "Kakera-Test/2.0",
			"no-proxy":             "localhost,127.0.0.1,.internal.lan",
			"log-level":            "debug",
		}
		if !maps.Equal(got, want) {
			t.Fatalf("buildReadOnlyGlobalOptions =\n%v\nwant:\n%v", got, want)
		}
		assertNoSecretsInStringMap(t, got,
			"SuperSecretRPC-123",
			"SuperSecretProxyPass-456",
			"SuperSecretS3-789",
			"SuperSecretSFTP-000",
			"proxyuser",
			"proxy.internal",
		)
	})

	t.Run("bt-disabled-omits-bt-keys", func(t *testing.T) {
		cfg := config.DefaultConfig()

		cfg.BT.Enabled = false
		cfg.Proxy.NoProxy = nil
		cfg.Log.Level = "error"

		got := buildReadOnlyGlobalOptions(cfg)
		want := map[string]string{"log-level": "error"}
		if !maps.Equal(got, want) {
			t.Fatalf("buildReadOnlyGlobalOptions(bt disabled) = %v, want %v", got, want)
		}
	})

	t.Run("bt-enabled-omits-empty-prefix-and-agent", func(t *testing.T) {
		cfg := config.DefaultConfig()

		cfg.BT.Enabled = true
		cfg.BT.ListenPort = 6881
		cfg.BT.PeerIDPrefix = ""
		cfg.BT.UserAgent = ""
		cfg.Log.Level = "info"

		got := buildReadOnlyGlobalOptions(cfg)
		if _, ok := got["peer-id-prefix"]; ok {
			t.Fatalf("empty PeerIDPrefix must be omitted: %v", got)
		}
		if _, ok := got["peer-agent"]; ok {
			t.Fatalf("empty UserAgent must be omitted: %v", got)
		}
		if got["listen-port"] != "6881" || got["log-level"] != "info" {
			t.Fatalf("unexpected remaining options: %v", got)
		}
	})

	t.Run("log-level-mappings", func(t *testing.T) {
		cases := []struct {
			raw    string
			want   string
			wantOK bool
		}{
			{"debug", "debug", true},
			{"DEBUG", "debug", true},
			{"info", "info", true},
			{" INFO ", "info", true},
			{"warn", "warn", true},
			{"warning", "warn", true},
			{"WARNING", "warn", true},
			{"error", "error", true},
			{"", "", false},
			{"trace", "", false},
		}
		for _, tc := range cases {
			cfg := config.DefaultConfig()
			cfg.BT.Enabled = false
			cfg.Log.Level = tc.raw
			got := buildReadOnlyGlobalOptions(cfg)
			v, ok := got["log-level"]
			if ok != tc.wantOK || v != tc.want {
				t.Errorf("log.level %q -> (%q, %v), want (%q, %v)", tc.raw, v, ok, tc.want, tc.wantOK)
			}
		}
	})

	t.Run("no-proxy-canonical-normalization-and-empty-omission", testBuildReadOnlyNoProxyNormalization)
	t.Run("bt-peer-id-prefix-and-user-agent-reject-control-chars-in-validate", testBTStringFieldsRejectControlChars)
	t.Run("with-bt-normalized-and-disabled", testBuildReadOnlyGlobalOptionsWithBT)
}

func testBuildReadOnlyGlobalOptionsWithBT(t *testing.T) {
	if got := buildReadOnlyGlobalOptionsWithBT(nil, bt.ClientRuntimeConfig{}, true); got != nil {
		t.Fatalf("buildReadOnlyGlobalOptionsWithBT(nil) = %v, want nil", got)
	}
	cfg := config.DefaultConfig()
	cfg.BT.Enabled = false
	cfg.Log.Level = "info"
	cfg.Proxy.NoProxy = []string{"localhost"}

	gotNorm := buildReadOnlyGlobalOptionsWithBT(cfg, bt.ClientRuntimeConfig{
		ListenPort: 0,
		EnableDHT:  true,
		EnablePEX:  false,
		EnableLPD:  true,
	}, true)
	wantNorm := map[string]string{
		"listen-port":          "0",
		"enable-dht":           "true",
		"enable-peer-exchange": "false",
		"bt-enable-lpd":        "true",
		"peer-id-prefix":       bt.DefaultPeerIDPrefix,
		"peer-agent":           bt.DefaultUserAgent,
		"no-proxy":             "localhost",
		"log-level":            "info",
	}
	if !maps.Equal(gotNorm, wantNorm) {
		t.Fatalf("buildReadOnlyGlobalOptionsWithBT(normalized) =\n%v\nwant:\n%v", gotNorm, wantNorm)
	}

	gotDisabled := buildReadOnlyGlobalOptionsWithBT(cfg, bt.ClientRuntimeConfig{
		ListenPort:   51413,
		PeerIDPrefix: "-KK9999-",
		UserAgent:    "Custom/1.0",
	}, false)
	wantDisabled := map[string]string{
		"no-proxy":  "localhost",
		"log-level": "info",
	}
	if !maps.Equal(gotDisabled, wantDisabled) {
		t.Fatalf("buildReadOnlyGlobalOptionsWithBT(disabled) = %v, want %v", gotDisabled, wantDisabled)
	}

	cfg.Log.Level = ""
	cfg.Proxy.NoProxy = nil
	if gotEmpty := buildReadOnlyGlobalOptionsWithBT(cfg, bt.ClientRuntimeConfig{}, false); gotEmpty != nil {
		t.Fatalf("buildReadOnlyGlobalOptionsWithBT(empty) = %v, want nil", gotEmpty)
	}
}

func testBuildReadOnlyNoProxyNormalization(t *testing.T) {
	cfg := config.DefaultConfig()

	cfg.BT.Enabled = false
	cfg.Log.Level = "info"
	cfg.Proxy.NoProxy = []string{"localhost\n", "  , 127.0.0.1 \t\n ", "   "}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate(padded no_proxy): %v", err)
	}
	got := buildReadOnlyGlobalOptions(cfg)
	if got["no-proxy"] != "localhost,127.0.0.1" {
		t.Fatalf("buildReadOnlyGlobalOptions[no-proxy] = %q, want %q", got["no-proxy"], "localhost,127.0.0.1")
	}

	cfg.Proxy.NoProxy = []string{"   ", "\t\r\n", " , , "}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate(all-empty no_proxy): %v", err)
	}
	gotEmpty := buildReadOnlyGlobalOptions(cfg)
	if v, exists := gotEmpty["no-proxy"]; exists {
		t.Fatalf("buildReadOnlyGlobalOptions unexpectedly emitted no-proxy=%q for empty tokens", v)
	}
}

func testBTStringFieldsRejectControlChars(t *testing.T) {
	for _, bad := range []string{"-KK\x00-", "-KK\x07-", "-KK\t-", "-KK\n-", "-KK\r-", "-KK\x1b-", "-KK\x7f-"} {
		cfgPrefix := config.DefaultConfig()
		cfgPrefix.BT.PeerIDPrefix = bad
		errPrefix := cfgPrefix.Validate()
		if errPrefix == nil {
			t.Errorf("cfg.Validate() accepted control char in PeerIDPrefix %q", bad)
		}

		cfgUA := config.DefaultConfig()
		cfgUA.BT.UserAgent = "Kakera" + bad
		errUA := cfgUA.Validate()
		if errUA == nil {
			t.Errorf("cfg.Validate() accepted control char in UserAgent %q", bad)
		}
	}
}

func assertNoSecretsInStringMap(t *testing.T, m map[string]string, forbidden ...string) {
	t.Helper()
	for k, v := range m {
		for _, secretStr := range forbidden {
			if strings.Contains(k, secretStr) || strings.Contains(v, secretStr) {
				t.Fatalf("read-only options leaked forbidden token %q in entry %q=%q", secretStr, k, v)
			}
		}
	}
}

func TestRunProcess_WireDisableIPv6AndReadOnlyGlobalOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	allReadOnlyKeys := []string{
		"listen-port",
		"enable-dht",
		"enable-peer-exchange",
		"bt-enable-lpd",
		"peer-id-prefix",
		"peer-agent",
		"no-proxy",
		"log-level",
	}

	t.Run("ipv4-only-bt-enabled-echoes-8-keys-and-omits-ipv6", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := filepath.Join(root, "ipv4-ro.yaml")
		const rpcSecret = "WireReadOnlySecret-99"
		const yamlDoc = `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  rpc_secret: WireReadOnlySecret-99
network:
  ip_preference: ipv4_only
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: true
  enable_lpd: false
  enable_port_forwarding: false
  peer_id_prefix: "-KK4242-"
  user_agent: "Kakera-WireTest/1.0"
proxy:
  all_proxy: "http://proxyuser:WireProxySecret-88@127.0.0.1:8888"
  no_proxy:
    - localhost
    - .corp.local
log:
  level: warn
`
		if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		args := []string{
			"serve",
			"--config", cfgPath,
			"--dir", filepath.Join(root, "dl"),
			"--state-dir", filepath.Join(root, "state"),
		}

		runServeTestSession(t, args, staticEnv{}, func(addr string) {
			verifyWiredIPv4OnlyAndReadOnlyOptions(t, addr, rpcSecret, allReadOnlyKeys)
		})
	})

	t.Run("ipv6-enabled-and-bt-disabled", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := filepath.Join(root, "ipv6-nobt.yaml")
		const yamlDoc = `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
network:
  ip_preference: auto
bt:
  enabled: false
log:
  level: debug
`
		if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		args := []string{
			"serve",
			"--config", cfgPath,
			"--dir", filepath.Join(root, "dl"),
			"--state-dir", filepath.Join(root, "state"),
		}

		runServeTestSession(t, args, staticEnv{}, func(addr string) {
			verifyWiredIPv6AndBTDisabled(t, addr)
		})
	})
}

func verifyWiredIPv4OnlyAndReadOnlyOptions(t *testing.T, addr, rpcSecret string, allReadOnlyKeys []string) {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	verResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":["token:`+rpcSecret+`"]}`)
	var verEnv struct {
		Result struct {
			EnabledFeatures []string `json:"enabledFeatures"`
		} `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(verResp), &verEnv); err != nil {
		t.Fatalf("unmarshal getVersion: %v (body=%s)", err, verResp)
	}
	if slices.Contains(verEnv.Result.EnabledFeatures, "IPv6") {
		t.Fatalf("enabledFeatures unexpectedly contains IPv6 under ipv4_only: %v", verEnv.Result.EnabledFeatures)
	}
	if slices.Contains(verEnv.Result.EnabledFeatures, "GZip") {
		t.Fatalf("enabledFeatures unexpectedly contains GZip: %v", verEnv.Result.EnabledFeatures)
	}
	for _, feat := range []string{"Async DNS", "BitTorrent", "HTTPS", "Message Digest", "SFTP"} {
		if !slices.Contains(verEnv.Result.EnabledFeatures, feat) {
			t.Fatalf("enabledFeatures = %v, missing %q", verEnv.Result.EnabledFeatures, feat)
		}
	}

	globalResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"2","method":"aria2.getGlobalOption","params":["token:`+rpcSecret+`"]}`)
	for _, secretStr := range []string{"WireProxySecret-88", "WireReadOnlySecret-99", "proxyuser"} {
		if strings.Contains(globalResp, secretStr) {
			t.Fatalf("getGlobalOption leaked secret %q: %s", secretStr, globalResp)
		}
	}
	var globalEnv struct {
		Result map[string]string `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(globalResp), &globalEnv); err != nil {
		t.Fatalf("unmarshal getGlobalOption: %v (body=%s)", err, globalResp)
	}
	wantGlobal := map[string]string{
		"listen-port":          "0",
		"enable-dht":           "false",
		"enable-peer-exchange": "true",
		"bt-enable-lpd":        "false",
		"peer-id-prefix":       "-KK4242-",
		"peer-agent":           "Kakera-WireTest/1.0",
		"no-proxy":             "localhost,.corp.local",
		"log-level":            "warn",
	}
	for k, wantV := range wantGlobal {
		if gotV, ok := globalEnv.Result[k]; !ok || gotV != wantV {
			t.Errorf("getGlobalOption[%q] = (%q, %v), want (%q, true)", k, gotV, ok, wantV)
		}
	}

	addResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"3","method":"aria2.addUri","params":["token:`+rpcSecret+`",["https://example.invalid/file.bin"],{"pause":"true"}]}`)
	var addEnv struct {
		Result string         `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := jsonv2.Unmarshal([]byte(addResp), &addEnv); err != nil || addEnv.Error != nil || len(addEnv.Result) != 16 {
		t.Fatalf("addUri paused task failed: resp=%s err=%v", addResp, err)
	}

	taskOptResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"4","method":"aria2.getOption","params":["token:`+rpcSecret+`","`+addEnv.Result+`"]}`)
	var taskOptEnv struct {
		Result map[string]string `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(taskOptResp), &taskOptEnv); err != nil {
		t.Fatalf("unmarshal getOption: %v (body=%s)", err, taskOptResp)
	}
	for _, k := range allReadOnlyKeys {
		if v, exists := taskOptEnv.Result[k]; exists {
			t.Errorf("getOption unexpectedly echoed read-only global option %q=%q", k, v)
		}
	}
	if taskOptEnv.Result["dir"] == "" {
		t.Fatalf("getOption missing backfilled default dir: %v", taskOptEnv.Result)
	}
}

func verifyWiredIPv6AndBTDisabled(t *testing.T, addr string) {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	verResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":[]}`)
	var verEnv struct {
		Result struct {
			EnabledFeatures []string `json:"enabledFeatures"`
		} `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(verResp), &verEnv); err != nil {
		t.Fatalf("unmarshal getVersion: %v (body=%s)", err, verResp)
	}
	if !slices.Contains(verEnv.Result.EnabledFeatures, "IPv6") {
		t.Fatalf("enabledFeatures = %v, want IPv6 when ip_preference=auto", verEnv.Result.EnabledFeatures)
	}
	if slices.Contains(verEnv.Result.EnabledFeatures, "BitTorrent") {
		t.Fatalf("enabledFeatures unexpectedly contains BitTorrent when bt.enabled=false: %v", verEnv.Result.EnabledFeatures)
	}
	if slices.Contains(verEnv.Result.EnabledFeatures, "GZip") {
		t.Fatalf("enabledFeatures unexpectedly contains GZip: %v", verEnv.Result.EnabledFeatures)
	}

	globalResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"2","method":"aria2.getGlobalOption","params":[]}`)
	var globalEnv struct {
		Result map[string]string `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(globalResp), &globalEnv); err != nil {
		t.Fatalf("unmarshal getGlobalOption: %v (body=%s)", err, globalResp)
	}
	if globalEnv.Result["log-level"] != "debug" {
		t.Fatalf("getGlobalOption[log-level] = %q, want debug", globalEnv.Result["log-level"])
	}
	for _, omitted := range []string{"listen-port", "enable-dht", "enable-peer-exchange", "bt-enable-lpd", "peer-id-prefix", "peer-agent", "no-proxy"} {
		if v, exists := globalEnv.Result[omitted]; exists {
			t.Errorf("getGlobalOption unexpectedly emitted %q=%q when bt disabled and no_proxy empty", omitted, v)
		}
	}
}

func TestRunProcess_YAMLNoProxyBlockScalarAndEmptyOmission(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("yaml-block-scalar-and-padded-entries-boot-and-echo-clean", testYAMLNoProxyBlockScalarBootsAndEchoes)
	t.Run("yaml-all-empty-no-proxy-boots-and-omits-key", testYAMLNoProxyEmptyBootsAndOmits)
}

func testYAMLNoProxyBlockScalarBootsAndEchoes(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, "noproxy-block.yaml")
	const yamlDoc = "server:\n" +
		"  listen_addr: 127.0.0.1\n" +
		"  listen_port: 0\n" +
		"bt:\n" +
		"  enabled: false\n" +
		"proxy:\n" +
		"  no_proxy:\n" +
		"    - |\n" +
		"      localhost\n" +
		"    - \"  , 127.0.0.1 \\t\\n \"\n" +
		"    - \"   \"\n" +
		"log:\n" +
		"  level: info\n"

	parsedCfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("config.LoadFromReader(block-scalar no_proxy): %v", err)
	}
	if valErr := parsedCfg.Validate(); valErr != nil {
		t.Fatalf("cfg.Validate(block-scalar no_proxy): %v", valErr)
	}
	if !slices.Equal(parsedCfg.Proxy.NoProxy, []string{"localhost\n", "  , 127.0.0.1 \t\n ", "   "}) {
		t.Fatalf("unexpected raw YAML NoProxy slice = %q", parsedCfg.Proxy.NoProxy)
	}

	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		opts := fetchGlobalOptionsForTest(t, addr)
		if got := opts["no-proxy"]; got != "localhost,127.0.0.1" {
			t.Fatalf("getGlobalOption[no-proxy] = %q, want %q", got, "localhost,127.0.0.1")
		}
	})
}

func testYAMLNoProxyEmptyBootsAndOmits(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, "noproxy-empty.yaml")
	const yamlDoc = "server:\n" +
		"  listen_addr: 127.0.0.1\n" +
		"  listen_port: 0\n" +
		"bt:\n" +
		"  enabled: false\n" +
		"proxy:\n" +
		"  no_proxy:\n" +
		"    - |\n" +
		"      ,\n" +
		"    - \"  \\t\\n \"\n" +
		"    - \"   \"\n" +
		"log:\n" +
		"  level: info\n"

	parsedCfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("config.LoadFromReader(empty no_proxy): %v", err)
	}
	if valErr := parsedCfg.Validate(); valErr != nil {
		t.Fatalf("cfg.Validate(empty no_proxy): %v", valErr)
	}

	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		opts := fetchGlobalOptionsForTest(t, addr)
		if v, exists := opts["no-proxy"]; exists {
			t.Fatalf("getGlobalOption unexpectedly emitted no-proxy=%q when all YAML entries are empty", v)
		}
	})
}

func fetchGlobalOptionsForTest(t *testing.T, addr string) map[string]string {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	globalResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"1","method":"aria2.getGlobalOption","params":[]}`)
	var globalEnv struct {
		Result map[string]string `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(globalResp), &globalEnv); err != nil {
		t.Fatalf("unmarshal getGlobalOption: %v (body=%s)", err, globalResp)
	}
	return globalEnv.Result
}
