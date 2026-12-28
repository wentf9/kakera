package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	jsonv2 "encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/sys"
)

func mustGenerateEd25519KnownHostsLine(t *testing.T, host string) []byte {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	const keyType = "ssh-ed25519"
	wire := make([]byte, 0, 4+len(keyType)+4+len(pub))
	wire = binary.BigEndian.AppendUint32(wire, uint32(len(keyType)))
	wire = append(wire, keyType...)
	wire = binary.BigEndian.AppendUint32(wire, uint32(len(pub)))
	wire = append(wire, pub...)
	return []byte(fmt.Sprintf("%s %s %s\n", host, keyType, base64.StdEncoding.EncodeToString(wire)))
}

func mustGeneratePKCS8ECDSAPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func assertReloaderDigest(t *testing.T, r *configReloader, key string, raw []byte, desc string) {
	t.Helper()
	got, ok := readReloaderDigest(r, key)
	if !ok || got != sha256.Sum256(raw) {
		t.Fatalf("%s: digest %s ok=%v mismatch", desc, key, ok)
	}
}

func mustApplyReloaderPatch(t *testing.T, ctx context.Context, r *configReloader, fields map[string]any, desc string) ReloadReport {
	t.Helper()
	rep, err := r.ApplyPatch(ctx, makeSparse(t, fields), false, true)
	if err != nil {
		t.Fatalf("ApplyPatch(%s): %v", desc, err)
	}
	assertDisjointSorted(t, rep)
	return rep
}

func readReloaderDigest(r *configReloader, key string) ([32]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sum, ok := r.fileDigests[key]
	return sum, ok
}

func getAria2GlobalOptions(t *testing.T, client *http.Client, baseURL, token string) map[string]string {
	t.Helper()
	code, resp := callEntryJSONRPC(t, client, baseURL, "aria2.getGlobalOption", "token:"+token)
	if code != http.StatusOK || resp["error"] != nil {
		t.Fatalf("aria2.getGlobalOption code=%d resp=%v", code, resp)
	}
	rawMap, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("aria2.getGlobalOption result type = %T", resp["result"])
	}
	out := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		if s, isStr := v.(string); isStr {
			out[k] = s
		}
	}
	return out
}

func getAria2EnabledFeatures(t *testing.T, client *http.Client, baseURL, token string) []string {
	t.Helper()
	code, resp := callEntryJSONRPC(t, client, baseURL, "aria2.getVersion", "token:"+token)
	if code != http.StatusOK || resp["error"] != nil {
		t.Fatalf("aria2.getVersion code=%d resp=%v", code, resp)
	}
	resMap, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("aria2.getVersion result type = %T", resp["result"])
	}
	rawList, _ := resMap["enabledFeatures"].([]any)
	out := make([]string, 0, len(rawList))
	for _, item := range rawList {
		if s, isStr := item.(string); isStr {
			out = append(out, s)
		}
	}
	return out
}

func getNativeAPIVersionProtocols(t *testing.T, client *http.Client, baseURL, token string) []string {
	t.Helper()
	code, _, body := doEntryHTTP(t, client, http.MethodGet, baseURL+"/kakera/api/v1/version", map[string]string{
		"Authorization": "Bearer " + token,
	}, "")
	if code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version code=%d body=%s", code, body)
	}
	var payload struct {
		Protocols []string `json:"protocols"`
	}
	if err := jsonv2.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("unmarshal /kakera/api/v1/version %q: %v", body, err)
	}
	return payload.Protocols
}

func assertNoBTGlobalOptions(t *testing.T, opts map[string]string) {
	t.Helper()
	if opts["listen-port"] != "0" || opts["enable-dht"] != "false" || opts["enable-peer-exchange"] != "false" || opts["bt-enable-lpd"] != "false" {
		t.Fatalf("expected disabled BT global options to be zero/false, got %v", opts)
	}
	for _, k := range []string{"peer-id-prefix", "peer-agent"} {
		if v, ok := opts[k]; ok {
			t.Fatalf("expected %q omitted from aria2 global options, got %q", k, v)
		}
	}
}

func assertDisjointSorted(t *testing.T, rep ReloadReport) {
	t.Helper()
	for name, list := range map[string][]string{
		"Applied":           rep.Applied,
		"DeferredUntilIdle": rep.DeferredUntilIdle,
		"RequiresRestart":   rep.RequiresRestart,
	} {
		if !slices.IsSorted(list) {
			t.Fatalf("%s not sorted: %v", name, list)
		}
		for i := 1; i < len(list); i++ {
			if list[i] == list[i-1] {
				t.Fatalf("%s contains duplicate %q: %v", name, list[i], list)
			}
		}
	}
	for _, k := range rep.Applied {
		if slices.Contains(rep.DeferredUntilIdle, k) || slices.Contains(rep.RequiresRestart, k) {
			t.Fatalf("key %q overlaps across Applied/DeferredUntilIdle/RequiresRestart: %+v", k, rep)
		}
	}
	for _, k := range rep.DeferredUntilIdle {
		if slices.Contains(rep.RequiresRestart, k) {
			t.Fatalf("key %q overlaps DeferredUntilIdle and RequiresRestart: %+v", k, rep)
		}
	}
}

func TestProtocolReload_S3AndSFTPPreflightZeroSideEffects(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	tmp := t.TempDir()
	khPath := filepath.Join(tmp, "known_hosts")
	corruptKey := filepath.Join(tmp, "corrupt.pem")
	mustWriteFile(t, khPath, mustGenerateEd25519KnownHostsLine(t, "sftp.example:22"))
	mustWriteFile(t, corruptKey, []byte("not-a-valid-private-key"))

	yamlDoc := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
log:
  level: info
bt:
  enabled: false
extproto:
  sftp:
    known_hosts_file: %q
    username: initial
`, khPath)
	f := startEntryDaemon(t, yamlDoc, nil, true)
	r := f.daemon.reloader

	cases := []struct {
		name  string
		patch map[string]any
		setup func()
	}{
		{
			name: "s3-unpaired-access-key",
			patch: map[string]any{
				"log.level":                 "debug",
				"extproto.s3.access_key_id": "AKIAONLY",
			},
		},
		{
			name: "sftp-passphrase-without-key",
			patch: map[string]any{
				"log.level":                "debug",
				"extproto.sftp.passphrase": "secret-pass",
			},
		},
		{
			name: "sftp-corrupt-private-key",
			patch: map[string]any{
				"log.level":                      "debug",
				"extproto.sftp.private_key_file": corruptKey,
			},
		},
		{
			name: "sftp-deleted-known-hosts-on-username-change",
			setup: func() {
				if err := os.Remove(khPath); err != nil {
					t.Fatalf("Remove known_hosts: %v", err)
				}
			},
			patch: map[string]any{
				"log.level":              "debug",
				"extproto.sftp.username": "rotated-user",
			},
		},
	}

	for _, tc := range cases {
		if tc.setup != nil {
			tc.setup()
		}
		if _, err := r.ApplyPatch(ctx, makeSparse(t, tc.patch), false, true); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("%s: err = %v, want config.ErrInvalidConfig", tc.name, err)
		}
		snap := r.Snapshot()
		if snap.Config.Log.Level != "info" || snap.Config.ExtProto.SFTP.Username != "initial" || snap.Config.ExtProto.S3.AccessKeyID != "" {
			t.Fatalf("%s: mutated state after failed preflight: log=%q user=%q s3=%q",
				tc.name, snap.Config.Log.Level, snap.Config.ExtProto.SFTP.Username, snap.Config.ExtProto.S3.AccessKeyID)
		}
	}
}

func TestProtocolReload_SFTPSamePathRotationAndClear(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	tmp := t.TempDir()
	khPath := filepath.Join(tmp, "known_hosts")
	pkPath := filepath.Join(tmp, "id_ecdsa")
	kh1 := mustGenerateEd25519KnownHostsLine(t, "sftp.example:22")
	pk1 := mustGeneratePKCS8ECDSAPEM(t)
	mustWriteFile(t, khPath, kh1)
	mustWriteFile(t, pkPath, pk1)

	yamlDoc := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
bt:
  enabled: false
extproto:
  sftp:
    known_hosts_file: %q
    private_key_file: %q
`, khPath, pkPath)
	f := startEntryDaemon(t, yamlDoc, nil, true)
	r := f.daemon.reloader

	assertReloaderDigest(t, r, sftpKnownHostsDigestKey, kh1, "initial")
	assertReloaderDigest(t, r, sftpPrivateKeyDigestKey, pk1, "initial")

	if rep, err := r.ReloadFromYAML(ctx, false, false, true); err != nil || rep.Reloaded || !rep.Unchanged {
		t.Fatalf("unchanged ReloadFromYAML = (%+v, %v)", rep, err)
	}

	kh2 := mustGenerateEd25519KnownHostsLine(t, "sftp.example:22")
	pk2 := mustGeneratePKCS8ECDSAPEM(t)
	mustWriteFile(t, khPath, kh2)
	mustWriteFile(t, pkPath, pk2)
	rep, err := r.ReloadFromYAML(ctx, false, false, true)
	if err != nil || !rep.Reloaded || rep.Unchanged || len(rep.Applied) != 0 {
		t.Fatalf("rotated ReloadFromYAML = (%+v, %v), want Reloaded=true Applied=nil", rep, err)
	}
	assertReloaderDigest(t, r, sftpKnownHostsDigestKey, kh2, "after ReloadFromYAML")
	assertReloaderDigest(t, r, sftpPrivateKeyDigestKey, pk2, "after ReloadFromYAML")

	mustWriteFile(t, pkPath, []byte("corrupt"))
	if _, err := r.ReloadFromYAML(ctx, false, false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("corrupt ReloadFromYAML = %v, want config.ErrInvalidConfig", err)
	}
	assertReloaderDigest(t, r, sftpPrivateKeyDigestKey, pk2, "after failed rotation")
	mustWriteFile(t, pkPath, pk2)

	samePatch := makeSparse(t, map[string]any{"extproto.sftp.known_hosts_file": khPath})
	if rep, err := r.ApplyPatch(ctx, samePatch, false, true); err != nil || rep.Reloaded || rep.Unchanged {
		t.Fatalf("first ApplyPatch(same path) = (%+v, %v)", rep, err)
	}
	if rep, err := r.ApplyPatch(ctx, samePatch, false, true); err != nil || rep.Reloaded || !rep.Unchanged {
		t.Fatalf("second ApplyPatch(same path unchanged) = (%+v, %v)", rep, err)
	}
	kh3 := mustGenerateEd25519KnownHostsLine(t, "sftp.example:22")
	mustWriteFile(t, khPath, kh3)
	rep, err = r.ApplyPatch(ctx, samePatch, false, true)
	if err != nil || !rep.Reloaded || rep.Unchanged || len(rep.Applied) != 0 {
		t.Fatalf("ApplyPatch(same path rotated) = (%+v, %v)", rep, err)
	}
	assertReloaderDigest(t, r, sftpKnownHostsDigestKey, kh3, "after ApplyPatch probe")

	if _, err := r.ApplyPatch(ctx, samePatch, true, true); err != nil {
		t.Fatalf("seed runtime override: %v", err)
	}
	kh4 := mustGenerateEd25519KnownHostsLine(t, "sftp.example:22")
	mustWriteFile(t, khPath, kh4)
	rep, err = r.ResetKeys(ctx, []string{"extproto.sftp.known_hosts_file"}, ResetScopeRuntime, true)
	if err != nil || !rep.Reloaded || len(rep.Applied) != 0 {
		t.Fatalf("ResetKeys(same path rotated) = (%+v, %v)", rep, err)
	}
	assertReloaderDigest(t, r, sftpKnownHostsDigestKey, kh4, "after ResetKeys probe")

	rep = mustApplyReloaderPatch(t, ctx, r, map[string]any{"extproto.sftp.known_hosts_file": ""}, "clear known_hosts")
	if !slices.Equal(rep.Applied, []string{"extproto.sftp.known_hosts_file"}) {
		t.Fatalf("clear known_hosts_file = %+v", rep)
	}
	if _, ok := readReloaderDigest(r, sftpKnownHostsDigestKey); ok {
		t.Fatal("expected known_hosts digest deleted after clearing path")
	}
}

func TestProtocolReload_SFTPRotationWithoutConfigFile(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	kh1 := mustGenerateEd25519KnownHostsLine(t, "db-sftp.example:22")
	mustWriteFile(t, khPath, kh1)

	f := startEntryDaemon(t, "", staticEnv{
		config.EnvListenAddr: "127.0.0.1",
		config.EnvListenPort: "0",
		config.EnvSecret:     "sec",
	}, false)
	r := f.daemon.reloader
	if r.cfgPath.IsSome() {
		t.Fatal("expected cfgPath.IsNone()")
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"extproto.sftp.known_hosts_file": khPath,
	}), false, true); err != nil {
		t.Fatalf("ApplyPatch(known_hosts_file): %v", err)
	}

	kh2 := mustGenerateEd25519KnownHostsLine(t, "db-sftp.example:22")
	mustWriteFile(t, khPath, kh2)
	rep, err := r.ReloadFromYAML(ctx, false, false, true)
	if err != nil || !rep.Reloaded || rep.Unchanged || len(rep.Applied) != 0 {
		t.Fatalf("ReloadFromYAML(no cfg file, rotated) = (%+v, %v)", rep, err)
	}
	if got, _ := readReloaderDigest(r, sftpKnownHostsDigestKey); got != sha256.Sum256(kh2) {
		t.Fatal("known_hosts digest not updated when cfgPath.IsNone()")
	}
}

func TestProtocolReload_BTToggleLimitsVersionAndRPCEcho(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	const tok = "sec"
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
compat:
  aria2:
    enabled: true
    secret: sec
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader
	baseURL := "http://" + r.Snapshot().BoundAddr

	if f.daemon.btEnabled {
		t.Fatal("daemon.btEnabled = true when bt.enabled=false")
	}
	if slices.Contains(getNativeAPIVersionProtocols(t, f.client, baseURL, tok), "bt") {
		t.Fatal("/kakera/api/v1/version unexpectedly listed bt while disabled")
	}
	if slices.Contains(getAria2EnabledFeatures(t, f.client, baseURL, tok), "BitTorrent") {
		t.Fatal("aria2.getVersion unexpectedly listed BitTorrent while disabled")
	}
	assertNoBTGlobalOptions(t, getAria2GlobalOptions(t, f.client, baseURL, tok))

	code, resp := callEntryJSONRPC(t, f.client, baseURL, "aria2.changeGlobalOption", "token:"+tok, map[string]any{
		"max-overall-download-limit": "131072",
		"max-overall-upload-limit":   "65536",
	})
	if code != http.StatusOK || resp["error"] != nil {
		t.Fatalf("changeGlobalOption while BT disabled: code=%d resp=%v", code, resp)
	}
	r.btWrapper.mu.RLock()
	cachedDL, cachedUL := r.btWrapper.globalDLLimiter, r.btWrapper.globalULBps
	r.btWrapper.mu.RUnlock()
	if cachedDL == nil || cachedUL != 65536 {
		t.Fatalf("cached limits = (dl=%v, ul=%d), want non-nil and 65536", cachedDL != nil, cachedUL)
	}

	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"bt.enabled":     true,
		"bt.listen_port": 0,
		"bt.enable_dht":  false,
		"bt.enable_pex":  false,
		"bt.enable_lpd":  false,
		"bt.user_agent":  "",
	}), false, true)
	if err != nil {
		t.Fatalf("enable BT: %v", err)
	}
	assertDisjointSorted(t, rep)
	if !slices.Contains(getNativeAPIVersionProtocols(t, f.client, baseURL, tok), "bt") {
		t.Fatal("/kakera/api/v1/version missing bt after enable")
	}
	if !slices.Contains(getAria2EnabledFeatures(t, f.client, baseURL, tok), "BitTorrent") {
		t.Fatal("aria2.getVersion missing BitTorrent after enable")
	}
	opts := getAria2GlobalOptions(t, f.client, baseURL, tok)
	if opts["peer-agent"] != bt.DefaultUserAgent || opts["peer-id-prefix"] != bt.DefaultPeerIDPrefix || opts["listen-port"] != "0" {
		t.Fatalf("unexpected enabled BT global options: %v", opts)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"bt.enabled": false}), false, true); err != nil {
		t.Fatalf("disable BT: %v", err)
	}
	if slices.Contains(getNativeAPIVersionProtocols(t, f.client, baseURL, tok), "bt") {
		t.Fatal("/kakera/api/v1/version still listed bt after disable")
	}
	if slices.Contains(getAria2EnabledFeatures(t, f.client, baseURL, tok), "BitTorrent") {
		t.Fatal("aria2.getVersion still listed BitTorrent after disable")
	}
	assertNoBTGlobalOptions(t, getAria2GlobalOptions(t, f.client, baseURL, tok))
}

func TestProtocolReload_BTActiveDrainDeferralAndAsyncRefresh(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	const tok = "sec"
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
  cors_allow_origin: https://ui.example
compat:
  aria2:
    enabled: true
    secret: sec
log:
  level: info
network:
  ip_preference: auto
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  user_agent: Init/1.0
`, nil, true)
	r := f.daemon.reloader
	baseURL := "http://" + r.Snapshot().BoundAddr

	if !f.daemon.btEnabled {
		t.Fatal("daemon.btEnabled = false when bt.enabled=true")
	}
	tk, eff := mustNewTestBTMagnetTask(t, 77)
	sess, err := r.btWrapper.Start(ctx, tk, eff, nopBTSessionCallbacks{})
	if err != nil {
		t.Fatalf("Start bt session: %v", err)
	}
	t.Cleanup(func() { _ = sess.Cancel(context.Background()) })

	rep := mustApplyReloaderPatch(t, ctx, r, map[string]any{"network.ip_preference": "ipv6_only"}, "ip_preference ipv6_only")
	if !slices.Equal(rep.Applied, []string{"network.ip_preference"}) || len(rep.DeferredUntilIdle) != 0 {
		t.Fatalf("auto->ipv6_only rep = %+v", rep)
	}

	rep = mustApplyReloaderPatch(t, ctx, r, map[string]any{"network.ip_preference": "ipv4_only"}, "ip_preference ipv4_only")
	if len(rep.Applied) != 0 || !slices.Equal(rep.DeferredUntilIdle, []string{"network.ip_preference"}) || !rep.Reloaded {
		t.Fatalf("ipv6_only->ipv4_only rep = %+v", rep)
	}
	if slices.Contains(getAria2EnabledFeatures(t, f.client, baseURL, tok), "IPv6") {
		t.Fatal("aria2.getVersion still contains IPv6 after ipv4_only")
	}

	rep = mustApplyReloaderPatch(t, ctx, r, map[string]any{
		"log.level":      "debug",
		"bt.listen_port": 17881,
		"bt.user_agent":  "Next/2.0",
	}, "mixed patch")
	wantPending := []string{"bt.listen_port", "bt.user_agent", "network.ip_preference"}
	if !slices.Equal(rep.Applied, []string{"log.level"}) ||
		!slices.Equal(rep.DeferredUntilIdle, []string{"bt.listen_port", "bt.user_agent"}) ||
		!slices.Equal(r.Snapshot().PendingFields, wantPending) {
		t.Fatalf("mixed patch rep=%+v pending=%v", rep, r.Snapshot().PendingFields)
	}

	rep = mustApplyReloaderPatch(t, ctx, r, map[string]any{"log.level": "warn"}, "unrelated log.level")
	if !slices.Equal(rep.Applied, []string{"log.level"}) || len(rep.DeferredUntilIdle) != 0 ||
		!slices.Equal(r.Snapshot().PendingFields, wantPending) {
		t.Fatalf("unrelated patch rep=%+v pending=%v", rep, r.Snapshot().PendingFields)
	}

	rep = mustApplyReloaderPatch(t, ctx, r, map[string]any{"bt.enabled": false}, "disable active BT")
	if len(rep.Applied) != 0 || !slices.Equal(rep.DeferredUntilIdle, []string{keyBTEnabled}) ||
		!slices.Equal(r.Snapshot().PendingFields, []string{keyBTEnabled}) {
		t.Fatalf("draining rep=%+v pending=%v", rep, r.Snapshot().PendingFields)
	}
	opts := getAria2GlobalOptions(t, f.client, baseURL, tok)
	assertNoBTGlobalOptions(t, opts)
	if opts["log-level"] != "warn" {
		t.Fatalf("log-level = %q while draining, want warn", opts["log-level"])
	}

	mustApplyReloaderPatch(t, ctx, r, map[string]any{"bt.enabled": true, "bt.listen_port": 17882}, "re-enable draining BT")
	opts = getAria2GlobalOptions(t, f.client, baseURL, tok)
	if opts["listen-port"] != "0" || opts["peer-agent"] != "Init/1.0" {
		t.Fatalf("pre-retire opts = %v, want listen-port=0 peer-agent=Init/1.0", opts)
	}

	if err := sess.Cancel(ctx); err != nil {
		t.Fatalf("sess.Cancel: %v", err)
	}
	waitUntil(t, 3*time.Second, "async RPC BT option refresh after idle promotion", func() bool {
		cur := getAria2GlobalOptions(t, f.client, baseURL, tok)
		return cur["listen-port"] == "17882" && cur["peer-agent"] == "Next/2.0" && cur["log-level"] == "warn"
	})
	assertBTAsyncRefreshPreservedRuntime(t, f.client, r, baseURL, tok)
}

func assertBTAsyncRefreshPreservedRuntime(t *testing.T, client *http.Client, r *configReloader, baseURL, tok string) {
	t.Helper()
	if pf := r.Snapshot().PendingFields; len(pf) != 0 {
		t.Fatalf("PendingFields after promotion = %v, want empty", pf)
	}
	code, hdr, _ := doEntryHTTP(t, client, http.MethodPost, baseURL+"/jsonrpc", map[string]string{
		"Origin":       "https://ui.example",
		"Content-Type": "application/json",
	}, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":["token:`+tok+`"]}`)
	if code != http.StatusOK || hdr.Get("Access-Control-Allow-Origin") != "https://ui.example" {
		t.Fatalf("CORS not preserved: code=%d header=%q", code, hdr.Get("Access-Control-Allow-Origin"))
	}
	if slices.Contains(getAria2EnabledFeatures(t, client, baseURL, tok), "IPv6") {
		t.Fatal("DisableIPv6 was lost after BT idle promotion")
	}
}

func TestProtocolReload_CommitFailureRollsBackAndDrainsCleanly(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	boom := errors.New("bt ctor failed")

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: false
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader

	failingBT, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(bt.Config) (managedBTEngine, error) {
		return nil, boom
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	t.Cleanup(func() { _ = failingBT.CloseContext(context.Background()) })

	r.mu.Lock()
	r.btWrapper = failingBT
	r.mu.Unlock()

	_, err = r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"api.enabled":    true,
		"proxy.no_proxy": []string{"example.com"},
		"bt.enabled":     true,
		"log.level":      "debug",
	}), false, true)
	if !errors.Is(err, boom) {
		t.Fatalf("ApplyPatch err = %v, want %v", err, boom)
	}
	snap := r.Snapshot()
	if snap.Config.API.Enabled || snap.Config.BT.Enabled || len(snap.Config.Proxy.NoProxy) != 0 || snap.Config.Log.Level != "info" {
		t.Fatalf("state not rolled back after commitProtocolReloadLocked failure: api=%v bt=%v noProxy=%v log=%q",
			snap.Config.API.Enabled, snap.Config.BT.Enabled, snap.Config.Proxy.NoProxy, snap.Config.Log.Level)
	}
	if len(snap.DBOverrides) != 0 {
		t.Fatalf("DBOverrides not rolled back: %v", snap.DBOverrides)
	}
	dbRows, dbErr := r.store.GetRuntimeConfig(ctx)
	if dbErr != nil || len(dbRows) != 0 {
		t.Fatalf("SQLite runtime_config not rolled back: rows=%v err=%v", dbRows, dbErr)
	}
	r.mu.Lock()
	hasAPI := r.apiHandler != nil
	r.mu.Unlock()
	if hasAPI {
		t.Fatal("apiHandler unexpectedly installed when protocol commit failed")
	}
}

func TestProtocolReload_DrainNurseryConcurrentClose(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	h := newTestReloader(t, nil, nil, nil, nil)
	r := h.reloader

	stop := make(chan struct{})
	n := mustNewBTTestNursery(t, ctx)
	for range 3 {
		mustGoBTTest(t, n, func(context.Context) error {
			for {
				select {
				case <-stop:
					return nil
				default:
				}
				r.scheduleBTIdleRetire()
			}
		})
	}
	time.Sleep(15 * time.Millisecond)
	r.Close()
	r.Close()
	close(stop)
	if err := n.Close(); err != nil {
		t.Fatalf("n.Close: %v", err)
	}
}

func TestProtocolReload_BTTrackerSubscribeSyncsImmediatelyAndHonorsProxy(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	var trOldHits, trNewHits atomic.Int32
	trOld := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		trOldHits.Add(1)
		_, _ = io.WriteString(w, "d8:intervali60e5:peers0:e")
	}))
	defer trOld.Close()
	trNew := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		trNewHits.Add(1)
		_, _ = io.WriteString(w, "d8:intervali60e5:peers0:e")
	}))
	defer trNew.Close()

	var fetchOld, fetchNew atomic.Int32
	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			time.Sleep(40 * time.Millisecond)
			fetchOld.Add(1)
			_, _ = io.WriteString(w, trOld.URL+"/announce\n")
		case "/new":
			time.Sleep(40 * time.Millisecond)
			fetchNew.Add(1)
			_, _ = io.WriteString(w, trNew.URL+"/announce\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer listSrv.Close()

	directRelease := make(chan struct{})
	var directOriginHits atomic.Int32
	directOrigin := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		directOriginHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-directRelease:
		}
	}))
	t.Cleanup(func() {
		close(directRelease)
		directOrigin.Close()
	})

	var proxyListHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyListHits.Add(1)
		_, _ = io.WriteString(w, "http://127.0.0.1:1/proxy-tracker\n")
	}))
	t.Cleanup(proxySrv.Close)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
compat:
  aria2:
    enabled: true
    secret: sec
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr

	patchOld := `{"patch":{"bt.tracker_subscribe_urls":["` + listSrv.URL + `/old"]}}`
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchOld)
	if status != http.StatusOK {
		t.Fatalf("PATCH /old status=%d body=%s", status, body)
	}
	if fetchOld.Load() < 1 {
		t.Fatalf("PATCH /old returned before fetching tracker subscription (fetchOld=%d)", fetchOld.Load())
	}

	patchNew := `{"patch":{"bt.tracker_subscribe_urls":["` + listSrv.URL + `/new"]}}`
	status, _, body = doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchNew)
	if status != http.StatusOK {
		t.Fatalf("PATCH /new status=%d body=%s", status, body)
	}
	if fetchNew.Load() < 1 {
		t.Fatalf("PATCH /new returned before fetching tracker subscription (fetchNew=%d)", fetchNew.Load())
	}

	const origAnnounce = "http://127.0.0.1:1/orig-announce"
	torrentBencode := fmt.Appendf(nil, "d8:announce%d:%s4:infod6:lengthi16384e4:name11:subtest.bin12:piece lengthi16384e6:pieces20:01234567890123456789ee", len(origAnnounce), origAnnounce)
	torrentB64 := base64.StdEncoding.EncodeToString(torrentBencode)

	addBody := `{"jsonrpc":"2.0","id":"1","method":"aria2.addTorrent","params":["token:sec","` + torrentB64 + `"]}`
	status, _, respBody := doEntryHTTP(t, f.client, http.MethodPost, baseURL+"/jsonrpc", map[string]string{"Content-Type": "application/json"}, addBody)
	if status != http.StatusOK {
		t.Fatalf("aria2.addTorrent status=%d body=%s", status, respBody)
	}
	var addEnv struct {
		Result string         `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := jsonv2.Unmarshal([]byte(respBody), &addEnv); err != nil || addEnv.Error != nil || len(addEnv.Result) != 16 {
		t.Fatalf("aria2.addTorrent unexpected response: %s (err=%v)", respBody, err)
	}
	taskID := addEnv.Result

	waitUntil(t, 5*time.Second, "new task announces to trNew and tellStatus exposes trNew", func() bool {
		if trNewHits.Load() == 0 {
			return false
		}
		stReq := `{"jsonrpc":"2.0","id":"2","method":"aria2.tellStatus","params":["token:sec","` + taskID + `"]}`
		stCode, _, stBody := doEntryHTTP(t, f.client, http.MethodPost, baseURL+"/jsonrpc", map[string]string{"Content-Type": "application/json"}, stReq)
		if stCode != http.StatusOK {
			return false
		}
		return strings.Contains(stBody, trNew.URL+"/announce") && !strings.Contains(stBody, trOld.URL+"/announce")
	})
	if trOldHits.Load() != 0 {
		t.Fatalf("new task unexpectedly announced to old tracker (old=%d)", trOldHits.Load())
	}

	rmReq := `{"jsonrpc":"2.0","id":"3","method":"aria2.forceRemove","params":["token:sec","` + taskID + `"]}`
	_, _, _ = doEntryHTTP(t, f.client, http.MethodPost, baseURL+"/jsonrpc", map[string]string{"Content-Type": "application/json"}, rmReq)

	patchProxy := `{"patch":{"proxy.all_proxy":"` + proxySrv.URL + `","bt.tracker_subscribe_urls":["` + directOrigin.URL + `/via-proxy.txt"]}}`
	start := time.Now()
	status, _, body = doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchProxy)
	elapsed := time.Since(start)
	if status != http.StatusOK {
		t.Fatalf("PATCH proxy+tracker status=%d body=%s", status, body)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("PATCH proxy+tracker took %v, expected fast completion without directOrigin hang", elapsed)
	}
	if proxyListHits.Load() < 1 {
		t.Fatalf("expected tracker subscription fetch to route through configured proxy.all_proxy (hits=%d)", proxyListHits.Load())
	}
	if directOriginHits.Load() != 0 {
		t.Fatalf("expected zero direct hits to directOrigin when proxy.all_proxy is patched atomically (hits=%d)", directOriginHits.Load())
	}
}

func TestProtocolReload_BTAntiLeechRuleSubscribeZeroDirectLeakWithProxy(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	directRelease := make(chan struct{})
	var directOriginHits atomic.Int32
	directOrigin := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		directOriginHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-directRelease:
		}
	}))
	t.Cleanup(func() {
		close(directRelease)
		directOrigin.Close()
	})

	var proxyRuleHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyRuleHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "cidr: 198.51.100.0/24\n")
	}))
	t.Cleanup(proxySrv.Close)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr

	patchBody := `{"patch":{"proxy.all_proxy":"` + proxySrv.URL + `","bt.anti_leech.enabled":true,"bt.anti_leech.rule_subscribe_urls":["` + directOrigin.URL + `/rules.txt"]}}`
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchBody)
	if status != http.StatusOK {
		t.Fatalf("PATCH proxy+anti_leech status=%d body=%s", status, body)
	}

	waitUntil(t, 3*time.Second, "anti-leech rule subscription fetched via proxySrv", func() bool {
		return proxyRuleHits.Load() >= 1
	})
	if directOriginHits.Load() != 0 {
		t.Fatalf("expected zero direct hits to directOrigin for anti-leech rule subscription (hits=%d)", directOriginHits.Load())
	}
}

func TestProtocolReload_UnrelatedChangesNeverBlockOnHangingTrackerSub(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	hangRelease := make(chan struct{})
	hangEntered := make(chan struct{})
	var enterOnce sync.Once
	hangSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		enterOnce.Do(func() { close(hangEntered) })
		select {
		case <-r.Context().Done():
		case <-hangRelease:
		}
	}))
	t.Cleanup(func() {
		close(hangRelease)
		hangSrv.Close()
	})

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
compat:
  aria2:
    enabled: true
    secret: sec
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  tracker_subscribe_urls:
    - "`+hangSrv.URL+`/hang.txt"
`, nil, true)

	waitSignal(t, hangEntered, 3*time.Second, "hanging tracker subscription request entered")

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr
	const maxUnrelatedLatency = 500 * time.Millisecond

	for _, tc := range []struct {
		name  string
		patch string
	}{
		{"log.level", `{"patch":{"log.level":"debug"}}`},
		{"proxy.no_proxy", `{"patch":{"proxy.no_proxy":["example.local"]}}`},
		{"network.ip_preference", `{"patch":{"network.ip_preference":"ipv4_only"}}`},
		{"bt.user_agent", `{"patch":{"bt.user_agent":"kakeraTest/2.0"}}`},
		{"bt.tracker_refresh_interval", `{"patch":{"bt.tracker_refresh_interval":"2h"}}`},
	} {
		start := time.Now()
		status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, tc.patch)
		elapsed := time.Since(start)
		if status != http.StatusOK {
			t.Fatalf("PATCH %s status=%d body=%s", tc.name, status, body)
		}
		if elapsed >= maxUnrelatedLatency {
			t.Fatalf("PATCH %s blocked for %v (>= %v) on hanging tracker subscription", tc.name, elapsed, maxUnrelatedLatency)
		}
	}

	for _, tc := range []struct {
		name string
		opts map[string]any
	}{
		{"no-proxy", map[string]any{"no-proxy": "other.local"}},
		{"disable-ipv6", map[string]any{"disable-ipv6": "false"}},
		{"peer-agent", map[string]any{"peer-agent": "kakeraTest/3.0"}},
	} {
		start := time.Now()
		code, resp := callEntryJSONRPC(t, f.client, baseURL, "aria2.changeGlobalOption", "token:sec", tc.opts)
		elapsed := time.Since(start)
		if code != http.StatusOK || resp["error"] != nil {
			t.Fatalf("aria2.changeGlobalOption(%s) code=%d resp=%v", tc.name, code, resp)
		}
		if elapsed >= maxUnrelatedLatency {
			t.Fatalf("aria2.changeGlobalOption(%s) blocked for %v (>= %v) on hanging tracker subscription", tc.name, elapsed, maxUnrelatedLatency)
		}
	}
}

func TestProtocolReload_ProxyOnlyChangeTriggersNonBlockingAsyncRefresh(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	var failTrackerHits, failRuleHits atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackers.txt":
			failTrackerHits.Add(1)
		case "/rules.txt":
			failRuleHits.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failSrv.Close)

	releaseProxy := make(chan struct{})
	var releaseProxyOnce sync.Once
	unlockProxy := func() { releaseProxyOnce.Do(func() { close(releaseProxy) }) }
	proxyTrackerEntered := make(chan struct{})
	proxyRuleEntered := make(chan struct{})
	var trackerEnterOnce, ruleEnterOnce sync.Once
	var proxyTrackerHits, proxyRuleHits atomic.Int32

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackers.txt":
			trackerEnterOnce.Do(func() { close(proxyTrackerEntered) })
			select {
			case <-r.Context().Done():
				return
			case <-releaseProxy:
			}
			proxyTrackerHits.Add(1)
			_, _ = io.WriteString(w, "http://127.0.0.1:1/proxy-async-tracker\n")
		case "/rules.txt":
			ruleEnterOnce.Do(func() { close(proxyRuleEntered) })
			select {
			case <-r.Context().Done():
				return
			case <-releaseProxy:
			}
			proxyRuleHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "cidr: 203.0.113.0/24\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		unlockProxy()
		proxySrv.Close()
	})

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  tracker_subscribe_urls:
    - "`+failSrv.URL+`/trackers.txt"
  anti_leech:
    enabled: true
    rule_subscribe_urls:
      - "`+failSrv.URL+`/rules.txt"
`, nil, true)

	waitUntil(t, 3*time.Second, "initial direct tracker and anti-leech fetches attempted", func() bool {
		return failTrackerHits.Load() >= 1 && failRuleHits.Load() >= 1
	})

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr

	start := time.Now()
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, `{"patch":{"proxy.all_proxy":"`+proxySrv.URL+`"}}`)
	elapsed := time.Since(start)
	if status != http.StatusOK {
		t.Fatalf("PATCH proxy-only status=%d body=%s", status, body)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("PATCH proxy-only blocked for %v while proxySrv was gated", elapsed)
	}

	waitSignal(t, proxyTrackerEntered, 3*time.Second, "async tracker refresh reached proxySrv")
	waitSignal(t, proxyRuleEntered, 3*time.Second, "async anti-leech rule refresh reached proxySrv")
	unlockProxy()

	waitUntil(t, 3*time.Second, "async tracker and anti-leech refreshes completed via proxySrv", func() bool {
		return proxyTrackerHits.Load() >= 1 && proxyRuleHits.Load() >= 1
	})
}

func TestProtocolReload_ReloaderCloseAbortsInFlightTrackerWait(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	hangRelease := make(chan struct{})
	hangEntered := make(chan struct{})
	var enterOnce sync.Once
	hangSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		enterOnce.Do(func() { close(hangEntered) })
		select {
		case <-r.Context().Done():
		case <-hangRelease:
		}
	}))
	t.Cleanup(func() {
		close(hangRelease)
		hangSrv.Close()
	})

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)

	patchErrCh := make(chan error, 1)
	n := mustNewBTTestNursery(t, context.Background())
	defer func() { _ = n.Close() }()
	mustGoBTTest(t, n, func(context.Context) error {
		_, err := f.daemon.reloader.ApplyPatch(
			context.Background(),
			makeSparse(t, map[string]any{"bt.tracker_subscribe_urls": []string{hangSrv.URL + "/hang.txt"}}),
			false,
			true,
		)
		patchErrCh <- err
		return nil
	})

	waitSignal(t, hangEntered, 3*time.Second, "hanging tracker subscription fetch started")

	closeStart := time.Now()
	f.daemon.reloader.Close()
	select {
	case err := <-patchErrCh:
		elapsed := time.Since(closeStart)
		if err != nil {
			t.Fatalf("ApplyPatch returned unexpected error on Close: %v", err)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("ApplyPatch took %v after reloader.Close(), want immediate abort (<500ms)", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ApplyPatch did not abort promptly after reloader.Close()")
	}
}

func TestProtocolReload_ProxyOnlyPreemptsHangingDirectTrackerAndRuleFetches(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	hangRelease := make(chan struct{})
	trackerHangEntered := make(chan struct{})
	ruleHangEntered := make(chan struct{})
	var trackerEnterOnce, ruleEnterOnce sync.Once
	var trackerHangCanceled, ruleHangCanceled atomic.Int32

	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackers.txt":
			trackerEnterOnce.Do(func() { close(trackerHangEntered) })
			select {
			case <-r.Context().Done():
				trackerHangCanceled.Add(1)
			case <-hangRelease:
			}
		case "/rules.txt":
			ruleEnterOnce.Do(func() { close(ruleHangEntered) })
			select {
			case <-r.Context().Done():
				ruleHangCanceled.Add(1)
			case <-hangRelease:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		close(hangRelease)
		hangSrv.Close()
	})

	var proxyTrackerHits, proxyRuleHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackers.txt":
			proxyTrackerHits.Add(1)
			_, _ = io.WriteString(w, "http://127.0.0.1:1/preempted-proxy-tracker\n")
		case "/rules.txt":
			proxyRuleHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "cidr: 203.0.113.0/24\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(proxySrv.Close)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  tracker_subscribe_urls:
    - "`+hangSrv.URL+`/trackers.txt"
  anti_leech:
    enabled: true
    rule_subscribe_urls:
      - "`+hangSrv.URL+`/rules.txt"
`, nil, true)

	waitSignal(t, trackerHangEntered, 3*time.Second, "hanging direct tracker fetch entered")
	waitSignal(t, ruleHangEntered, 3*time.Second, "hanging direct anti-leech rule fetch entered")

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr

	start := time.Now()
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, `{"patch":{"proxy.all_proxy":"`+proxySrv.URL+`"}}`)
	elapsed := time.Since(start)
	if status != http.StatusOK {
		t.Fatalf("PATCH proxy-only status=%d body=%s", status, body)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("PATCH proxy-only blocked for %v (>= 500ms) while direct fetches hung", elapsed)
	}

	waitUntil(t, 2*time.Second, "preempted tracker and anti-leech refreshes completed through proxySrv", func() bool {
		m := f.daemon.reloader.btWrapper.AntiLeechMetrics()
		return proxyTrackerHits.Load() >= 1 &&
			proxyRuleHits.Load() >= 1 &&
			trackerHangCanceled.Load() >= 1 &&
			ruleHangCanceled.Load() >= 1 &&
			m.RuleRefreshesOK >= 1
	})
	if m := f.daemon.reloader.btWrapper.AntiLeechMetrics(); m.RuleRefreshesError != 0 {
		t.Fatalf("expected RuleRefreshesError == 0 after preempted refresh, got %+v", m)
	}
}

func TestProtocolReload_ProxyWithDefaultUserAgentNormalizationTriggersAsyncRefresh(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	var failTrackerHits, failRuleHits atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackers.txt":
			failTrackerHits.Add(1)
		case "/rules.txt":
			failRuleHits.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failSrv.Close)

	var proxyTrackerHits, proxyRuleHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackers.txt":
			proxyTrackerHits.Add(1)
			_, _ = io.WriteString(w, "http://127.0.0.1:1/ua-norm-proxy-tracker\n")
		case "/rules.txt":
			proxyRuleHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "cidr: 198.51.100.0/24\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(proxySrv.Close)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  user_agent: ""
  tracker_subscribe_urls:
    - "`+failSrv.URL+`/trackers.txt"
  anti_leech:
    enabled: true
    rule_subscribe_urls:
      - "`+failSrv.URL+`/rules.txt"
`, nil, true)

	if got := f.daemon.reloader.Snapshot().Config.BT.UserAgent; got != "" {
		t.Fatalf("initial BT.UserAgent = %q, want empty string", got)
	}
	waitUntil(t, 3*time.Second, "initial direct tracker and anti-leech fetches attempted", func() bool {
		return failTrackerHits.Load() >= 1 && failRuleHits.Load() >= 1
	})

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr
	patchBody := `{"patch":{"proxy.all_proxy":"` + proxySrv.URL + `","bt.user_agent":"` + bt.DefaultUserAgent + `"}}`
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchBody)
	if status != http.StatusOK {
		t.Fatalf("PATCH proxy+default_ua status=%d body=%s", status, body)
	}
	if got := f.daemon.reloader.Snapshot().Config.BT.UserAgent; got != bt.DefaultUserAgent {
		t.Fatalf("patched BT.UserAgent = %q, want %q", got, bt.DefaultUserAgent)
	}

	waitUntil(t, 3*time.Second, "async proxied tracker and anti-leech refreshes triggered despite empty->default user_agent change", func() bool {
		return proxyTrackerHits.Load() >= 1 &&
			proxyRuleHits.Load() >= 1 &&
			f.daemon.reloader.btWrapper.AntiLeechMetrics().RuleRefreshesOK >= 1
	})
}

func TestProtocolReload_CommitSkipsBTWhenS3Fails(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: false
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader

	var factoryCalls atomic.Int32
	btWrap, err := newToggleableBTEngineWithFactory(
		newTestBTBaseConfig(nil, nil, nil),
		newTestBTAppConfig(false),
		func(cfg bt.Config) (managedBTEngine, error) {
			factoryCalls.Add(1)
			return newFakeManagedBTEngine(cfg), nil
		},
	)
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	t.Cleanup(func() { _ = btWrap.CloseContext(context.Background()) })

	r.mu.Lock()
	origBT := r.btWrapper
	r.btWrapper = btWrap
	s3Eng := r.s3Engine
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.btWrapper = origBT
		r.mu.Unlock()
	})

	s3Prep, err := s3Eng.PrepareUpdate(s3ConfigFromApp(extproto.BaseConfig{}, config.S3Config{Region: "us-west-2"}))
	if err != nil {
		t.Fatalf("s3Engine.PrepareUpdate: %v", err)
	}
	s3Prep.Abort()

	btStaged, err := btWrap.PrepareWithDefer(newTestBTAppConfig(true), true)
	if err != nil {
		t.Fatalf("btWrap.PrepareWithDefer: %v", err)
	}
	staged := &stagedProtocolReload{
		s3:                 s3Prep,
		bt:                 btStaged,
		btDeferredSubStart: true,
	}

	r.mu.Lock()
	deferred, sftpRotated, btSubStartDeferred, commitErr := r.commitProtocolReloadLocked(ctx, staged)
	r.mu.Unlock()
	if commitErr == nil {
		t.Fatal("commitProtocolReloadLocked = nil, want S3 commit error")
	}
	if len(deferred) != 0 || sftpRotated || btSubStartDeferred {
		t.Fatalf("commitProtocolReloadLocked = (deferred=%v sftpRotated=%v btSubStartDeferred=%v), want empty/false/false",
			deferred, sftpRotated, btSubStartDeferred)
	}
	if factoryCalls.Load() != 0 || btWrap.IsEnabled() {
		t.Fatalf("BT was committed despite S3 failure (factoryCalls=%d enabled=%v)", factoryCalls.Load(), btWrap.IsEnabled())
	}
	if !btStaged.consumed {
		t.Fatal("staged.bt was not aborted when S3 commit failed")
	}
}

func newDirectLeakDetectorServer(t *testing.T) (srv *httptest.Server, trackerHits, ruleHits, totalHits *atomic.Int32) {
	t.Helper()
	trackerHits = &atomic.Int32{}
	ruleHits = &atomic.Int32{}
	totalHits = &atomic.Int32{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		switch r.URL.Path {
		case "/trackers.txt":
			trackerHits.Add(1)
			_, _ = io.WriteString(w, "http://127.0.0.1:1/leaked-tracker\n")
		case "/rules.txt":
			ruleHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "cidr: 203.0.113.0/24\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		if totalHits.Load() != 0 || trackerHits.Load() != 0 || ruleHits.Load() != 0 {
			t.Errorf("directOrigin received leaked direct hits: total=%d trackers=%d rules=%d",
				totalHits.Load(), trackerHits.Load(), ruleHits.Load())
		}
	})
	return srv, trackerHits, ruleHits, totalHits
}

func installClosingProxyOnSave(t *testing.T, r *configReloader) {
	t.Helper()
	rawDNS, err := config.DefaultConfig().NewDNSResolver()
	if err != nil {
		t.Fatalf("NewDNSResolver: %v", err)
	}
	t.Cleanup(func() { _ = rawDNS.Close() })
	failingProxy, err := newSwappableProxyRouter(config.DefaultConfig(), rawDNS)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	t.Cleanup(func() { _ = failingProxy.Close() })

	r.mu.Lock()
	origProxy := r.proxyWrapper
	origStore := r.store
	r.proxyWrapper = failingProxy
	r.store = &onSaveRuntimeConfigRepo{
		runtimeConfigRepo: origStore,
		onSave:            func() { _ = failingProxy.Close() },
	}
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.proxyWrapper = origProxy
		r.store = origStore
		r.mu.Unlock()
	})
}

func installClosingProxyOnCoreReload(t *testing.T, r *configReloader) {
	t.Helper()
	rawDNS, err := config.DefaultConfig().NewDNSResolver()
	if err != nil {
		t.Fatalf("NewDNSResolver: %v", err)
	}
	t.Cleanup(func() { _ = rawDNS.Close() })
	failingProxy, err := newSwappableProxyRouter(config.DefaultConfig(), rawDNS)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	t.Cleanup(func() { _ = failingProxy.Close() })

	r.mu.Lock()
	origProxy := r.proxyWrapper
	origApplyGlobal := r.applyGlobal
	r.proxyWrapper = failingProxy
	r.applyGlobal = func(ctx context.Context, snap engine.GlobalRuntimeSnapshot) error {
		_ = failingProxy.Close()
		return origApplyGlobal(ctx, snap)
	}
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.proxyWrapper = origProxy
		r.applyGlobal = origApplyGlobal
		r.mu.Unlock()
	})
}

func assertBTWaitTrackerSyncPrompt(t *testing.T, btWrap *toggleableBTEngine) {
	t.Helper()
	shortCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := btWrap.WaitTrackerSync(shortCtx); err != nil {
		t.Fatalf("WaitTrackerSync failed or wedged after rollback: %v", err)
	}
}

func TestProtocolReload_NetworkCommitFailureRollsBackDeferredBTSubscribersWithoutDirectLeak(t *testing.T) {
	t.Run("bt_enabled_empty_urls_http_patch", testNetworkCommitFailureEmptyURLsHTTPPatch)
	t.Run("bt_enabled_existing_urls_http_patch", testNetworkCommitFailureExistingURLsHTTPPatch)
	t.Run("bt_disabled_to_enabled_apply_patch", testNetworkCommitFailureDisabledToEnabledPatch)
	t.Run("reload_from_yaml_network_commit_failure", testNetworkCommitFailureReloadFromYAML)
}

func testNetworkCommitFailureEmptyURLsHTTPPatch(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	directOrigin, trackerHits, ruleHits, totalHits := newDirectLeakDetectorServer(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)
	r := f.daemon.reloader
	installClosingProxyOnSave(t, r)

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr
	patchBody := `{"patch":{"proxy.all_proxy":"http://127.0.0.1:1","bt.tracker_subscribe_urls":["` +
		directOrigin.URL + `/trackers.txt"],"bt.anti_leech.enabled":true,"bt.anti_leech.rule_subscribe_urls":["` +
		directOrigin.URL + `/rules.txt"]}}`
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchBody)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("PATCH status = %d, want 503 (body=%s)", status, body)
	}

	assertBTWaitTrackerSyncPrompt(t, r.btWrapper)
	shortCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	trackers, err := r.btWrapper.RefreshTrackers(shortCtx)
	if err != nil || len(trackers) != 0 {
		t.Fatalf("RefreshTrackers after rollback = (%v, %v), want empty/nil", trackers, err)
	}

	time.Sleep(100 * time.Millisecond)
	if totalHits.Load() != 0 || trackerHits.Load() != 0 || ruleHits.Load() != 0 {
		t.Fatalf("directOrigin leaked hits: total=%d trackers=%d rules=%d",
			totalHits.Load(), trackerHits.Load(), ruleHits.Load())
	}

	snap := r.Snapshot()
	if !snap.Config.BT.Enabled ||
		len(snap.Config.BT.TrackerSubscribeURLs) != 0 ||
		snap.Config.BT.AntiLeech.Enabled ||
		len(snap.Config.BT.AntiLeech.RuleSubscribeURLs) != 0 ||
		snap.Config.Proxy.Target.Kind != ports.ProxyKindDirect ||
		len(snap.DBOverrides) != 0 {
		t.Fatalf("Snapshot did not preserve pre-reload config: bt=%+v proxy=%v db=%v",
			snap.Config.BT, snap.Config.Proxy.Target.Kind, snap.DBOverrides)
	}
}

func testNetworkCommitFailureExistingURLsHTTPPatch(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	directOrigin, trackerHits, ruleHits, totalHits := newDirectLeakDetectorServer(t)

	var oldTrackerHits, oldRuleHits atomic.Int32
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old-trackers.txt":
			oldTrackerHits.Add(1)
			_, _ = io.WriteString(w, "http://127.0.0.1:1/old-tracker\n")
		case "/old-rules.txt":
			oldRuleHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "cidr: 198.51.100.0/24\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(oldSrv.Close)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  tracker_subscribe_urls:
    - "`+oldSrv.URL+`/old-trackers.txt"
  anti_leech:
    enabled: true
    rule_subscribe_urls:
      - "`+oldSrv.URL+`/old-rules.txt"
`, nil, true)
	r := f.daemon.reloader

	assertBTWaitTrackerSyncPrompt(t, r.btWrapper)
	waitUntil(t, 3*time.Second, "initial oldSrv tracker and anti-leech rule syncs completed", func() bool {
		return oldTrackerHits.Load() >= 1 && oldRuleHits.Load() >= 1 && r.btWrapper.AntiLeechMetrics().RuleRefreshesOK >= 1
	})
	beforeOldTrackers := oldTrackerHits.Load()
	beforeOldRules := oldRuleHits.Load()

	installClosingProxyOnSave(t, r)

	authHdr := map[string]string{
		"Authorization": "Bearer sec",
		"Content-Type":  "application/json",
	}
	baseURL := "http://" + f.daemon.addr
	patchBody := `{"patch":{"proxy.all_proxy":"http://127.0.0.1:1","bt.tracker_subscribe_urls":["` +
		directOrigin.URL + `/trackers.txt"],"bt.anti_leech.enabled":true,"bt.anti_leech.rule_subscribe_urls":["` +
		directOrigin.URL + `/rules.txt"]}}`
	status, _, body := doEntryHTTP(t, f.client, http.MethodPatch, baseURL+"/kakera/api/v1/config", authHdr, patchBody)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("PATCH status = %d, want 503 (body=%s)", status, body)
	}

	assertBTWaitTrackerSyncPrompt(t, r.btWrapper)
	shortCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	trackers, err := r.btWrapper.RefreshTrackers(shortCtx)
	if err != nil || !slices.Equal(trackers, []string{"http://127.0.0.1:1/old-tracker"}) {
		t.Fatalf("RefreshTrackers after rollback = (%v, %v), want old-tracker", trackers, err)
	}
	ruleRes, err := r.btWrapper.RefreshAntiLeechRules(shortCtx)
	if err != nil || ruleRes.SubscribedCIDRCount != 1 {
		t.Fatalf("RefreshAntiLeechRules after rollback = (%+v, %v), want 1 CIDR from oldSrv", ruleRes, err)
	}
	if oldTrackerHits.Load() <= beforeOldTrackers || oldRuleHits.Load() <= beforeOldRules {
		t.Fatalf("expected rolled-back oldSrv subscribers to fetch again: trackers %d->%d rules %d->%d",
			beforeOldTrackers, oldTrackerHits.Load(), beforeOldRules, oldRuleHits.Load())
	}

	time.Sleep(100 * time.Millisecond)
	if totalHits.Load() != 0 || trackerHits.Load() != 0 || ruleHits.Load() != 0 {
		t.Fatalf("directOrigin leaked hits: total=%d trackers=%d rules=%d",
			totalHits.Load(), trackerHits.Load(), ruleHits.Load())
	}

	snap := r.Snapshot()
	if !slices.Equal(snap.Config.BT.TrackerSubscribeURLs, []string{oldSrv.URL + "/old-trackers.txt"}) ||
		!slices.Equal(snap.Config.BT.AntiLeech.RuleSubscribeURLs, []string{oldSrv.URL + "/old-rules.txt"}) ||
		snap.Config.Proxy.Target.Kind != ports.ProxyKindDirect ||
		len(snap.DBOverrides) != 0 {
		t.Fatalf("Snapshot did not preserve pre-reload oldSrv URLs: trackers=%v rules=%v proxy=%v db=%v",
			snap.Config.BT.TrackerSubscribeURLs, snap.Config.BT.AntiLeech.RuleSubscribeURLs,
			snap.Config.Proxy.Target.Kind, snap.DBOverrides)
	}
}

func testNetworkCommitFailureDisabledToEnabledPatch(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	directOrigin, trackerHits, ruleHits, totalHits := newDirectLeakDetectorServer(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader
	installClosingProxyOnSave(t, r)

	_, err := r.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
		"proxy.all_proxy":                   "http://127.0.0.1:1",
		"bt.enabled":                        true,
		"bt.listen_port":                    0,
		"bt.enable_dht":                     false,
		"bt.enable_pex":                     false,
		"bt.enable_lpd":                     false,
		"bt.tracker_subscribe_urls":         []string{directOrigin.URL + "/trackers.txt"},
		"bt.anti_leech.enabled":             true,
		"bt.anti_leech.rule_subscribe_urls": []string{directOrigin.URL + "/rules.txt"},
	}), false, true)
	if !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("ApplyPatch err = %v, want sys.ErrRouterClosed", err)
	}
	if r.btWrapper.IsEnabled() {
		t.Fatal("btWrapper remained enabled after partial-commit rollback")
	}
	assertBTWaitTrackerSyncPrompt(t, r.btWrapper)

	time.Sleep(100 * time.Millisecond)
	if totalHits.Load() != 0 || trackerHits.Load() != 0 || ruleHits.Load() != 0 {
		t.Fatalf("directOrigin leaked hits: total=%d trackers=%d rules=%d",
			totalHits.Load(), trackerHits.Load(), ruleHits.Load())
	}

	snap := r.Snapshot()
	if snap.Config.BT.Enabled ||
		len(snap.Config.BT.TrackerSubscribeURLs) != 0 ||
		snap.Config.BT.AntiLeech.Enabled ||
		len(snap.Config.BT.AntiLeech.RuleSubscribeURLs) != 0 ||
		snap.Config.Proxy.Target.Kind != ports.ProxyKindDirect ||
		len(snap.DBOverrides) != 0 {
		t.Fatalf("Snapshot mutated after rollback: bt=%+v proxy=%v db=%v",
			snap.Config.BT, snap.Config.Proxy.Target.Kind, snap.DBOverrides)
	}
}

func testNetworkCommitFailureReloadFromYAML(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	directOrigin, trackerHits, ruleHits, totalHits := newDirectLeakDetectorServer(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
storage:
  duplicate_policy: reject
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)
	r := f.daemon.reloader
	installClosingProxyOnCoreReload(t, r)

	nextYAML := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
storage:
  duplicate_policy: skip
proxy:
  all_proxy: "http://127.0.0.1:1"
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
  tracker_subscribe_urls:
    - "` + directOrigin.URL + `/trackers.txt"
  anti_leech:
    enabled: true
    rule_subscribe_urls:
      - "` + directOrigin.URL + `/rules.txt"
`
	mustWriteFile(t, f.cfgFile, []byte(nextYAML))

	if _, err := r.ReloadFromYAML(context.Background(), false, false, true); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("ReloadFromYAML err = %v, want sys.ErrRouterClosed", err)
	}
	assertBTWaitTrackerSyncPrompt(t, r.btWrapper)

	time.Sleep(100 * time.Millisecond)
	if totalHits.Load() != 0 || trackerHits.Load() != 0 || ruleHits.Load() != 0 {
		t.Fatalf("directOrigin leaked hits on YAML reload failure: total=%d trackers=%d rules=%d",
			totalHits.Load(), trackerHits.Load(), ruleHits.Load())
	}

	snap := r.Snapshot()
	if !snap.Config.BT.Enabled ||
		len(snap.Config.BT.TrackerSubscribeURLs) != 0 ||
		snap.Config.BT.AntiLeech.Enabled ||
		len(snap.Config.BT.AntiLeech.RuleSubscribeURLs) != 0 ||
		snap.Config.Proxy.Target.Kind != ports.ProxyKindDirect ||
		snap.Config.Storage.DuplicatePolicy != "reject" {
		t.Fatalf("Snapshot mutated after YAML reload rollback: dup=%q bt=%+v proxy=%v",
			snap.Config.Storage.DuplicatePolicy, snap.Config.BT, snap.Config.Proxy.Target.Kind)
	}
}
