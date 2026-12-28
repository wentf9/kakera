//go:build ignore

// aria2c_compare runs a reproducible end-to-end benchmark suite comparing Kakera and aria2c
// across cold-start idle RSS, single-file & multi-task HTTP throughput/peak RSS,
// heterogeneous straggler handling, and SIGKILL abrupt crash recovery.
//
// Usage:
//
//	go run ./scripts/bench/aria2c_compare.go --kakera ./bin/kakera --aria2c aria2c
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	kiB = 1 << 10
	miB = 1 << 20
)

type benchConfig struct {
	kakeraBin    string
	aria2cBin    string
	runs         int
	multitaskRun int
	crashRuns    int
	jsonOut      string
	scenarios    map[string]bool
	workRoot     string
}

type benchReport struct {
	TimestampUTC string              `json:"timestamp_utc"`
	Host         hostMetadata        `json:"host"`
	Binaries     binaryMetadata      `json:"binaries"`
	Idle         []idleSummary       `json:"idle"`
	Throughput   []throughputSummary `json:"throughput"`
	Straggler    []stragglerSummary  `json:"straggler"`
	MultiTask    []multiTaskSummary  `json:"multitask"`
	Crash        []crashSummary      `json:"crash"`
	Notes        []string            `json:"notes,omitempty"`
}

type hostMetadata struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	NumCPU    int    `json:"num_cpu"`
	GoVersion string `json:"go_version"`
	Kernel    string `json:"kernel"`
	CPUModel  string `json:"cpu_model"`
	MemTotal  string `json:"mem_total"`
}

type binaryMetadata struct {
	KakeraPath    string `json:"kakera_path"`
	KakeraVersion string `json:"kakera_version"`
	KakeraBytes   int64  `json:"kakera_bytes"`
	Aria2cPath    string `json:"aria2c_path"`
	Aria2cVersion string `json:"aria2c_version"`
	Aria2cBytes   int64  `json:"aria2c_bytes"`
}

type idleSummary struct {
	Engine        string    `json:"engine"`
	ConfigLabel   string    `json:"config_label"`
	Runs          int       `json:"runs"`
	MedianRSSMiB  float64   `json:"median_rss_mib"`
	MinRSSMiB     float64   `json:"min_rss_mib"`
	MaxRSSMiB     float64   `json:"max_rss_mib"`
	MedianHWMMiB  float64   `json:"median_hwm_mib"`
	SampleRSSMiBs []float64 `json:"sample_rss_mibs"`
}

type throughputRun struct {
	ElapsedSec     float64 `json:"elapsed_sec"`
	ThroughputMiBs float64 `json:"throughput_mibs"`
	IdleRSSMiB     float64 `json:"idle_rss_mib"`
	PeakRSSMiB     float64 `json:"peak_rss_mib"`
	VmHWMMiB       float64 `json:"vmhwm_mib"`
	SHA256OK       bool    `json:"sha256_ok"`
}

type throughputSummary struct {
	Scenario         string          `json:"scenario"`
	Engine           string          `json:"engine"`
	ConfigLabel      string          `json:"config_label"`
	PayloadMiB       int64           `json:"payload_mib"`
	Connections      int             `json:"connections"`
	Runs             int             `json:"runs"`
	MedianMiBs       float64         `json:"median_mibs"`
	MinMiBs          float64         `json:"min_mibs"`
	MaxMiBs          float64         `json:"max_mibs"`
	MedianElapsedSec float64         `json:"median_elapsed_sec"`
	MedianPeakRSSMiB float64         `json:"median_peak_rss_mib"`
	MedianVmHWMMiB   float64         `json:"median_vmhwm_mib"`
	AllSHA256OK      bool            `json:"all_sha256_ok"`
	RawRuns          []throughputRun `json:"raw_runs"`
}

type stragglerRun struct {
	ElapsedSec       float64 `json:"elapsed_sec"`
	ThroughputMiBs   float64 `json:"throughput_mibs"`
	HTTPRequests     int64   `json:"http_requests"`
	HTTPBytesServed  int64   `json:"http_bytes_served"`
	AmplificationPct float64 `json:"amplification_pct"`
	SHA256OK         bool    `json:"sha256_ok"`
}

type stragglerSummary struct {
	Engine           string         `json:"engine"`
	ConfigLabel      string         `json:"config_label"`
	PayloadMiB       int64          `json:"payload_mib"`
	Connections      int            `json:"connections"`
	SlowConnRateKiBs int64          `json:"slow_conn_rate_kibs"`
	Runs             int            `json:"runs"`
	MedianElapsedSec float64        `json:"median_elapsed_sec"`
	MedianMiBs       float64        `json:"median_mibs"`
	MedianRequests   float64        `json:"median_requests"`
	MedianAmpPct     float64        `json:"median_amp_pct"`
	AllSHA256OK      bool           `json:"all_sha256_ok"`
	RawRuns          []stragglerRun `json:"raw_runs"`
}

type multiTaskSummary struct {
	Engine           string          `json:"engine"`
	ConfigLabel      string          `json:"config_label"`
	TaskCount        int             `json:"task_count"`
	PerTaskMiB       int64           `json:"per_task_mib"`
	ConnectionsEach  int             `json:"connections_each"`
	Runs             int             `json:"runs"`
	MedianMiBs       float64         `json:"median_mibs"`
	MedianElapsedSec float64         `json:"median_elapsed_sec"`
	MedianPeakRSSMiB float64         `json:"median_peak_rss_mib"`
	MedianVmHWMMiB   float64         `json:"median_vmhwm_mib"`
	AllSHA256OK      bool            `json:"all_sha256_ok"`
	RawRuns          []throughputRun `json:"raw_runs"`
}

type crashRun struct {
	KilledAtBytes         int64    `json:"killed_at_bytes"`
	KilledAtPct           float64  `json:"killed_at_pct"`
	FinalPathExposedDirty bool     `json:"final_path_exposed_dirty"`
	PartOrCtrlFiles       []string `json:"part_or_ctrl_files"`
	AutoRecovered         bool     `json:"auto_recovered"`
	RecoveryElapsedSec    float64  `json:"recovery_elapsed_sec"`
	TotalHTTPBytesServed  int64    `json:"total_http_bytes_served"`
	RedownloadWasteMiB    float64  `json:"redownload_waste_mib"`
	RedownloadWastePct    float64  `json:"redownload_waste_pct"`
	SHA256OK              bool     `json:"sha256_ok"`
	Note                  string   `json:"note,omitempty"`
}

type crashSummary struct {
	Scenario              string     `json:"scenario"`
	Engine                string     `json:"engine"`
	ConfigLabel           string     `json:"config_label"`
	PayloadMiB            int64      `json:"payload_mib"`
	Runs                  int        `json:"runs"`
	AutoRecoveredCount    int        `json:"auto_recovered_count"`
	DirtyTargetExposedCnt int        `json:"dirty_target_exposed_count"`
	SHA256OKCount         int        `json:"sha256_ok_count"`
	MedianWastePct        float64    `json:"median_waste_pct"`
	MedianRecoverySec     float64    `json:"median_recovery_sec"`
	RawRuns               []crashRun `json:"raw_runs"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "[bench] ERROR: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("aria2c_compare", flag.ContinueOnError)
	var cfg benchConfig
	var scenariosCSV string
	var selfTest bool
	fs.BoolVar(&selfTest, "self-test", false, "run internal helper self-tests and exit")
	fs.StringVar(&cfg.kakeraBin, "kakera", "./bin/kakera", "path to kakera binary")
	fs.StringVar(&cfg.aria2cBin, "aria2c", "aria2c", "path to aria2c binary")
	fs.IntVar(&cfg.runs, "runs", 5, "number of iterations for single-file throughput scenarios")
	fs.IntVar(&cfg.multitaskRun, "multitask-runs", 3, "number of iterations for idle/straggler/multi-task scenarios")
	fs.IntVar(&cfg.crashRuns, "crash-runs", 3, "number of iterations for SIGKILL crash-recovery scenarios")
	fs.StringVar(&cfg.jsonOut, "json", "", "optional path to write JSON benchmark report")
	fs.StringVar(&scenariosCSV, "scenarios", "all", "comma-separated scenarios: all|idle|throughput|straggler|multitask|crash")
	fs.StringVar(&cfg.workRoot, "workdir", "", "optional base directory for temporary benchmark files (defaults to os.TempDir)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if selfTest {
		if err := runSelfTest(); err != nil {
			return err
		}
		fmt.Println("[bench] self-test PASS")
		return nil
	}
	if cfg.runs < 1 || cfg.multitaskRun < 1 || cfg.crashRuns < 1 {
		return errors.New("run counts must be >= 1")
	}

	cfg.scenarios = parseScenarios(scenariosCSV)

	var err error
	cfg.kakeraBin, err = resolveExecutable(cfg.kakeraBin)
	if err != nil {
		return fmt.Errorf("resolve kakera binary: %w", err)
	}
	cfg.aria2cBin, err = resolveExecutable(cfg.aria2cBin)
	if err != nil {
		return fmt.Errorf("resolve aria2c binary: %w", err)
	}

	report := benchReport{
		TimestampUTC: time.Now().UTC().Format(time.RFC3339),
		Host:         collectHostMetadata(),
		Binaries:     collectBinaryMetadata(cfg.kakeraBin, cfg.aria2cBin),
	}

	fmt.Printf("=== Kakera vs aria2c Benchmark Suite ===\n")
	fmt.Printf("Host:   %s/%s, %d CPUs (%s), Kernel %s, Mem %s\n",
		report.Host.OS, report.Host.Arch, report.Host.NumCPU, report.Host.CPUModel, report.Host.Kernel, report.Host.MemTotal)
	fmt.Printf("Kakera: %s (%.2f MiB) -> %s\n", report.Binaries.KakeraVersion, float64(report.Binaries.KakeraBytes)/miB, report.Binaries.KakeraPath)
	fmt.Printf("aria2c: %s (%.2f MiB) -> %s\n\n", report.Binaries.Aria2cVersion, float64(report.Binaries.Aria2cBytes)/miB, report.Binaries.Aria2cPath)

	if cfg.scenarios["idle"] {
		if err := runIdleSuite(&cfg, &report); err != nil {
			return fmt.Errorf("idle suite: %w", err)
		}
	}
	if cfg.scenarios["throughput"] {
		if err := runThroughputSuite(&cfg, &report); err != nil {
			return fmt.Errorf("throughput suite: %w", err)
		}
	}
	if cfg.scenarios["straggler"] {
		if err := runStragglerSuite(&cfg, &report); err != nil {
			return fmt.Errorf("straggler suite: %w", err)
		}
	}
	if cfg.scenarios["multitask"] {
		if err := runMultiTaskSuite(&cfg, &report); err != nil {
			return fmt.Errorf("multitask suite: %w", err)
		}
	}
	if cfg.scenarios["crash"] {
		if err := runCrashSuite(&cfg, &report); err != nil {
			return fmt.Errorf("crash suite: %w", err)
		}
	}

	if cfg.jsonOut != "" {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal report: %w", err)
		}
		if err := os.WriteFile(cfg.jsonOut, append(raw, '\n'), 0o644); err != nil {
			return fmt.Errorf("write json report: %w", err)
		}
		fmt.Printf("\nWrote JSON report to %s\n", cfg.jsonOut)
	}
	return nil
}

func parseScenarios(csv string) map[string]bool {
	all := []string{"idle", "throughput", "straggler", "multitask", "crash"}
	out := make(map[string]bool)
	for _, p := range strings.Split(csv, ",") {
		s := strings.ToLower(strings.TrimSpace(p))
		if s == "" || s == "all" {
			for _, k := range all {
				out[k] = true
			}
			return out
		}
		out[s] = true
	}
	return out
}

func resolveExecutable(p string) (string, error) {
	if strings.ContainsRune(p, os.PathSeparator) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", err
		}
		return abs, nil
	}
	return exec.LookPath(p)
}

func collectHostMetadata() hostMetadata {
	meta := hostMetadata{
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		NumCPU:    runtime.NumCPU(),
		GoVersion: runtime.Version(),
	}
	if out, err := exec.Command("uname", "-r").Output(); err == nil {
		meta.Kernel = strings.TrimSpace(string(out))
	}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "model name") {
				if _, val, ok := strings.Cut(line, ":"); ok {
					meta.CPUModel = strings.TrimSpace(val)
					break
				}
			}
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kibVal, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						meta.MemTotal = fmt.Sprintf("%.1f GiB", float64(kibVal)/(1024*1024))
					}
				}
				break
			}
		}
	}
	return meta
}

func collectBinaryMetadata(kakeraBin, aria2cBin string) binaryMetadata {
	var meta binaryMetadata
	meta.KakeraPath = kakeraBin
	meta.Aria2cPath = aria2cBin
	if fi, err := os.Stat(kakeraBin); err == nil {
		meta.KakeraBytes = fi.Size()
	}
	if fi, err := os.Stat(aria2cBin); err == nil {
		meta.Aria2cBytes = fi.Size()
	}
	if out, err := exec.Command(kakeraBin, "version").CombinedOutput(); err == nil {
		meta.KakeraVersion = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command(aria2cBin, "--version").CombinedOutput(); err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 0 {
			meta.Aria2cVersion = strings.TrimSpace(lines[0])
		}
	}
	return meta
}

// --- Deterministic HTTP Range Server ---

type fileSpec struct {
	size         int64
	etag         string
	tile         []byte
	throttleBps  *atomic.Int64
	slowFirstReq bool
	slowRateBps  int64
	reqCount     *atomic.Int64
	bytesServed  *atomic.Int64
}

func newFileSpec(seed uint64, size int64, etag string) *fileSpec {
	return &fileSpec{
		size:        size,
		etag:        etag,
		tile:        makeDeterministicTile(seed, 1*miB),
		throttleBps: new(atomic.Int64),
		reqCount:    new(atomic.Int64),
		bytesServed: new(atomic.Int64),
	}
}

func (f *fileSpec) sha256Hex() string {
	h := sha256.New()
	rem := f.size
	for rem > 0 {
		chunk := min(rem, int64(len(f.tile)))
		_, _ = h.Write(f.tile[:chunk])
		rem -= chunk
	}
	return hex.EncodeToString(h.Sum(nil))
}

func makeDeterministicTile(seed uint64, size int) []byte {
	buf := make([]byte, size)
	x := seed ^ 0x9e3779b97f4a7c15
	for i := 0; i+8 <= len(buf); i += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		binary.LittleEndian.PutUint64(buf[i:], x)
	}
	return buf
}

func startBenchServer(routes map[string]*fileSpec) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spec, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveFile(w, r, spec)
	}))
}

func serveFile(w http.ResponseWriter, r *http.Request, spec *fileSpec) {
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", spec.etag)
	w.Header().Set("Last-Modified", "Wed, 21 Oct 2025 07:28:00 GMT")
	w.Header().Set("Content-Type", "application/octet-stream")

	start, end, status := resolveRange(r, spec)
	if status == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", spec.size))
		w.WriteHeader(status)
		return
	}
	length := end - start + 1
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, spec.size))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}

	reqSeq := spec.reqCount.Add(1)
	slowThisReq := spec.slowFirstReq && reqSeq == 1 && spec.slowRateBps > 0
	streamRange(r.Context(), w, spec, start, end+1, slowThisReq)
}

func resolveRange(r *http.Request, spec *fileSpec) (start, end int64, status int) {
	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		return 0, spec.size - 1, http.StatusOK
	}
	if ifRange := strings.TrimSpace(r.Header.Get("If-Range")); ifRange != "" && ifRange != spec.etag {
		return 0, spec.size - 1, http.StatusOK
	}
	rest, ok := strings.CutPrefix(rangeHdr, "bytes=")
	if !ok {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	startStr, endStr, ok := strings.Cut(rest, "-")
	if !ok || startStr == "" {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	s, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || s < 0 || s >= spec.size {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	e := spec.size - 1
	if trimmedEnd := strings.TrimSpace(endStr); trimmedEnd != "" {
		parsedEnd, err := strconv.ParseInt(trimmedEnd, 10, 64)
		if err != nil || parsedEnd < s {
			return 0, 0, http.StatusRequestedRangeNotSatisfiable
		}
		e = min(parsedEnd, spec.size-1)
	}
	return s, e, http.StatusPartialContent
}

func streamRange(ctx context.Context, w http.ResponseWriter, spec *fileSpec, start, endExcl int64, slowThisReq bool) {
	tileLen := int64(len(spec.tile))
	pos := start
	for pos < endExcl {
		if ctx.Err() != nil {
			return
		}
		tileOff := pos % tileLen
		chunkLen := min(endExcl-pos, tileLen-tileOff)
		bps := spec.throttleBps.Load()
		if slowThisReq && (bps == 0 || spec.slowRateBps < bps) {
			bps = spec.slowRateBps
		}
		if bps > 0 {
			const pacedChunk int64 = 32 * kiB
			chunkLen = min(chunkLen, pacedChunk)
		}
		n, err := w.Write(spec.tile[tileOff : tileOff+chunkLen])
		if n > 0 {
			spec.bytesServed.Add(int64(n))
			pos += int64(n)
		}
		if err != nil || n == 0 {
			return
		}
		if bps > 0 {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			delay := time.Duration(int64(n)*int64(time.Second)/bps) + time.Millisecond
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}
}

// --- Process & RPC Management ---

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

type daemonProc struct {
	engine  string
	cmd     *exec.Cmd
	addr    string
	rpcPath string
	waitCh  chan error
	stderr  syncBuffer
	stopped atomic.Bool
}

func (d *daemonProc) rpcURL() string {
	return "http://" + d.addr + d.rpcPath
}

func reserveLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func startKakeraOnPort(bin, dlDir, stateDir string, extraArgs ...string) (*daemonProc, error) {
	return startKakeraOnPortWithEnv(bin, dlDir, stateDir, nil, extraArgs...)
}

func startKakeraOnPortWithEnv(bin, dlDir, stateDir string, extraEnv []string, extraArgs ...string) (*daemonProc, error) {
	port, err := reserveLoopbackPort()
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	args := []string{
		"serve",
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--listen-addr", "127.0.0.1",
		"--listen-port", strconv.Itoa(port),
		"--log-level", "warn",
		"--log-format", "json",
	}
	args = append(args, extraArgs...)
	env := buildKakeraDaemonEnv(os.Environ(), extraEnv)
	return startRPCDaemon("kakera", bin, addr, "/jsonrpc", env, args)
}

func buildKakeraDaemonEnv(baseEnv, extraEnv []string) []string {
	out := make([]string, 0, len(baseEnv)+len(extraEnv)+2)
	for _, entry := range baseEnv {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || isKakeraEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range []string{
		"KAKERA_COMPAT_ARIA2_ENABLED=true",
		"KAKERA_COMPAT_ARIA2_PATH_PREFIX=",
	} {
		out = upsertEnvEntry(out, entry)
	}
	for _, entry := range extraEnv {
		out = upsertEnvEntry(out, entry)
	}
	return out
}

func isKakeraEnvKey(key string) bool {
	return len(key) >= len("KAKERA_") && strings.EqualFold(key[:len("KAKERA_")], "KAKERA_")
}

func upsertEnvEntry(env []string, entry string) []string {
	key, _, hasEq := strings.Cut(entry, "=")
	if !hasEq || key == "" {
		return env
	}
	replaced := false
	dst := env[:0]
	for _, existing := range env {
		existingKey, _, ok := strings.Cut(existing, "=")
		if ok && strings.EqualFold(existingKey, key) {
			if !replaced {
				dst = append(dst, entry)
				replaced = true
			}
			continue
		}
		dst = append(dst, existing)
	}
	if !replaced {
		dst = append(dst, entry)
	}
	return dst
}

func startAria2cOnPort(bin, dlDir string, extraArgs ...string) (*daemonProc, error) {
	port, err := reserveLoopbackPort()
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	args := []string{
		"--no-conf=true",
		"--enable-rpc=true",
		"--rpc-listen-all=false",
		"--rpc-listen-port=" + strconv.Itoa(port),
		"--dir=" + dlDir,
		"--file-allocation=none",
		"--continue=true",
		"--auto-file-renaming=false",
		"--allow-overwrite=true",
		"--quiet=true",
	}
	args = append(args, extraArgs...)
	return startRPCDaemon("aria2c", bin, addr, "/jsonrpc", nil, args)
}

func startRPCDaemon(engine, bin, addr, rpcPath string, env, args []string) (*daemonProc, error) {
	cmd := exec.Command(bin, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	d := &daemonProc{
		engine:  engine,
		cmd:     cmd,
		addr:    addr,
		rpcPath: rpcPath,
		waitCh:  make(chan error, 1),
	}
	cmd.Stdout = io.Discard
	cmd.Stderr = &d.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", engine, err)
	}
	go func() { d.waitCh <- cmd.Wait() }()

	if err := waitRPCReady(d, 10*time.Second); err != nil {
		d.Kill()
		return nil, fmt.Errorf("%s failed readiness: %w (stderr=%s)", engine, err, d.Stderr())
	}
	return d, nil
}

func (d *daemonProc) PID() int { return d.cmd.Process.Pid }

func (d *daemonProc) Stderr() string {
	return d.stderr.String()
}

func (d *daemonProc) StopGracefully() error {
	if d.stopped.Swap(true) {
		return nil
	}
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.waitCh:
		return nil
	case <-time.After(10 * time.Second):
		_ = d.cmd.Process.Kill()
		<-d.waitCh
		return errors.New("timed out on graceful stop; killed")
	}
}

func (d *daemonProc) Kill() {
	if d.stopped.Swap(true) {
		return
	}
	_ = d.cmd.Process.Kill()
	<-d.waitCh
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func callRPC(client *http.Client, rpcURL, method string, params []any) (json.RawMessage, error) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "bench",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	resp, err := client.Post(rpcURL, "application/json", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var env rpcEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode rpc (%d): %w (body=%s)", resp.StatusCode, err, string(raw))
	}
	if env.Error != nil {
		return nil, fmt.Errorf("rpc %s error %d: %s", method, env.Error.Code, env.Error.Message)
	}
	return env.Result, nil
}

func waitRPCReady(d *daemonProc, timeout time.Duration) error {
	client := &http.Client{Timeout: 1 * time.Second}
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-d.waitCh:
			d.stopped.Store(true)
			return fmt.Errorf("process exited early: %v", err)
		default:
		}
		if _, err := callRPC(client, d.rpcURL(), "aria2.getVersion", []any{}); err == nil {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return errors.New("timed out waiting for JSON-RPC readiness")
}

func addURI(client *http.Client, rpcURL, url string, opts map[string]any) (string, error) {
	raw, err := callRPC(client, rpcURL, "aria2.addUri", []any{[]string{url}, opts})
	if err != nil {
		return "", err
	}
	var gid string
	if err := json.Unmarshal(raw, &gid); err != nil {
		return "", err
	}
	return gid, nil
}

func tellStatus(client *http.Client, rpcURL, gid string) (map[string]any, error) {
	raw, err := callRPC(client, rpcURL, "aria2.tellStatus", []any{gid})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func waitComplete(client *http.Client, rpcURL, gid string, timeout time.Duration) (map[string]any, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := tellStatus(client, rpcURL, gid)
		if err != nil {
			return nil, err
		}
		switch st["status"] {
		case "complete":
			return st, nil
		case "error", "removed":
			return st, fmt.Errorf("task %s ended with status=%v errorCode=%v errorMessage=%v",
				gid, st["status"], st["errorCode"], st["errorMessage"])
		}
		time.Sleep(15 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for GID %s", gid)
}

// --- Linux /proc Memory Sampling ---

type procMem struct {
	rssBytes int64
	hwmBytes int64
}

func readProcMem(pid int) (procMem, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return procMem{}, err
	}
	var m procMem
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			m.rssBytes = parseProcKiB(line)
		} else if strings.HasPrefix(line, "VmHWM:") {
			m.hwmBytes = parseProcKiB(line)
		}
	}
	if m.rssBytes <= 0 {
		return procMem{}, fmt.Errorf("VmRSS missing for pid %d", pid)
	}
	return m, nil
}

func parseProcKiB(line string) int64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	v, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return v * kiB
}

func samplePeakMem(ctx context.Context, pid int, peakRSS, peakHWM *atomic.Int64) {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if m, err := readProcMem(pid); err == nil {
			updateMax(peakRSS, m.rssBytes)
			updateMax(peakHWM, m.hwmBytes)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func updateMax(dst *atomic.Int64, val int64) {
	for {
		cur := dst.Load()
		if val <= cur {
			return
		}
		if dst.CompareAndSwap(cur, val) {
			return
		}
	}
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func makeTempDir(cfg *benchConfig, pattern string) (string, error) {
	return os.MkdirTemp(cfg.workRoot, pattern)
}

// --- Scenario A: Cold-Start Idle RSS ---

func runIdleSuite(cfg *benchConfig, report *benchReport) error {
	fmt.Println("--- [A] Cold-Start Idle RSS ---")
	type spec struct {
		engine string
		label  string
		start  func(root string) (*daemonProc, error)
	}
	cases := []spec{
		{
			engine: "kakera",
			label:  "default + compat.aria2 (WebUI + API v1 + BT, 64M buffer)",
			start: func(root string) (*daemonProc, error) {
				return startKakeraOnPort(cfg.kakeraBin, filepath.Join(root, "dl"), filepath.Join(root, "state"))
			},
		},
		{
			engine: "aria2c",
			label:  "default RPC daemon (16M disk cache)",
			start: func(root string) (*daemonProc, error) {
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"))
			},
		},
	}

	for _, c := range cases {
		var rssVals, hwmVals []float64
		for range cfg.multitaskRun {
			root, err := makeTempDir(cfg, "bench-idle-*")
			if err != nil {
				return err
			}
			_ = os.MkdirAll(filepath.Join(root, "dl"), 0o755)
			_ = os.MkdirAll(filepath.Join(root, "state"), 0o755)
			d, err := c.start(root)
			if err != nil {
				_ = os.RemoveAll(root)
				return err
			}
			time.Sleep(500 * time.Millisecond)
			m, memErr := readProcMem(d.PID())
			_ = d.StopGracefully()
			_ = os.RemoveAll(root)
			if memErr != nil {
				return memErr
			}
			rssVals = append(rssVals, float64(m.rssBytes)/miB)
			hwmVals = append(hwmVals, float64(m.hwmBytes)/miB)
		}
		sum := idleSummary{
			Engine:        c.engine,
			ConfigLabel:   c.label,
			Runs:          cfg.multitaskRun,
			MedianRSSMiB:  median(rssVals),
			MinRSSMiB:     slices.Min(rssVals),
			MaxRSSMiB:     slices.Max(rssVals),
			MedianHWMMiB:  median(hwmVals),
			SampleRSSMiBs: rssVals,
		}
		report.Idle = append(report.Idle, sum)
		fmt.Printf("  %-8s [%-50s] median RSS=%.2f MiB (min=%.2f, max=%.2f), HWM=%.2f MiB\n",
			sum.Engine, sum.ConfigLabel, sum.MedianRSSMiB, sum.MinRSSMiB, sum.MaxRSSMiB, sum.MedianHWMMiB)
	}
	fmt.Println()
	return nil
}

// --- Scenario B: Single-File High-Throughput ---

func runThroughputSuite(cfg *benchConfig, report *benchReport) error {
	fmt.Println("--- [B] Single-File HTTP Throughput & Peak RSS (512 MiB) ---")
	const payloadBytes int64 = 512 * miB
	spec := newFileSpec(404, payloadBytes, `"bench-512m-v1"`)
	wantHash := spec.sha256Hex()
	srv := startBenchServer(map[string]*fileSpec{"/payload-512m.bin": spec})
	defer srv.Close()

	type tpCase struct {
		scenario    string
		engine      string
		label       string
		connections int
		start       func(root string) (*daemonProc, error)
	}
	cases := []tpCase{
		{
			scenario:    "single-512m-16conn-16m-cache",
			engine:      "kakera",
			label:       "16 conns, 16M disk buffer (KAKERA_DISK_BUFFER_BUDGET=16M)",
			connections: 16,
			start: func(root string) (*daemonProc, error) {
				return startKakeraOnPortWithEnv(cfg.kakeraBin, filepath.Join(root, "dl"), filepath.Join(root, "state"),
					[]string{"KAKERA_DISK_BUFFER_BUDGET=16M"})
			},
		},
		{
			scenario:    "single-512m-16conn-16m-cache",
			engine:      "aria2c",
			label:       "16 conns, default 16M disk cache",
			connections: 16,
			start: func(root string) (*daemonProc, error) {
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"))
			},
		},
		{
			scenario:    "single-512m-16conn-64m-cache",
			engine:      "kakera",
			label:       "16 conns, default 64M disk buffer",
			connections: 16,
			start: func(root string) (*daemonProc, error) {
				return startKakeraOnPort(cfg.kakeraBin, filepath.Join(root, "dl"), filepath.Join(root, "state"))
			},
		},
		{
			scenario:    "single-512m-16conn-64m-cache",
			engine:      "aria2c",
			label:       "16 conns, tuned 64M disk cache (--disk-cache=64M)",
			connections: 16,
			start: func(root string) (*daemonProc, error) {
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"), "--disk-cache=64M")
			},
		},
		{
			scenario:    "single-512m-64conn",
			engine:      "kakera",
			label:       "64 conns, default 64M disk buffer (aria2c caps -x at 16)",
			connections: 64,
			start: func(root string) (*daemonProc, error) {
				return startKakeraOnPort(cfg.kakeraBin, filepath.Join(root, "dl"), filepath.Join(root, "state"))
			},
		},
	}

	client := &http.Client{Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()

	for _, c := range cases {
		var runs []throughputRun
		var speeds, elapsedVals, peakVals, hwmVals []float64
		allOK := true

		for i := range cfg.runs {
			root, err := makeTempDir(cfg, "bench-tp-*")
			if err != nil {
				return err
			}
			dlDir := filepath.Join(root, "dl")
			_ = os.MkdirAll(dlDir, 0o755)
			_ = os.MkdirAll(filepath.Join(root, "state"), 0o755)

			d, err := c.start(root)
			if err != nil {
				_ = os.RemoveAll(root)
				return err
			}
			time.Sleep(250 * time.Millisecond)
			idleMem, _ := readProcMem(d.PID())

			var peakRSS, peakHWM atomic.Int64
			peakRSS.Store(idleMem.rssBytes)
			peakHWM.Store(idleMem.hwmBytes)
			sampleCtx, cancelSample := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				samplePeakMem(sampleCtx, d.PID(), &peakRSS, &peakHWM)
			}()

			outName := fmt.Sprintf("out-%d.bin", i)
			t0 := time.Now()
			gid, err := addURI(client, d.rpcURL(), srv.URL+"/payload-512m.bin", map[string]any{
				"out":                       outName,
				"split":                     strconv.Itoa(c.connections),
				"max-connection-per-server": strconv.Itoa(c.connections),
				"min-split-size":            "2M",
			})
			if err == nil {
				_, err = waitComplete(client, d.rpcURL(), gid, 120*time.Second)
			}
			elapsed := time.Since(t0)
			if m, mErr := readProcMem(d.PID()); mErr == nil {
				updateMax(&peakRSS, m.rssBytes)
				updateMax(&peakHWM, m.hwmBytes)
			}
			cancelSample()
			wg.Wait()
			_ = d.StopGracefully()

			if err != nil {
				_ = os.RemoveAll(root)
				return fmt.Errorf("%s (%s) run %d: %w", c.engine, c.scenario, i+1, err)
			}

			gotHash, gotLen, hashErr := sha256File(filepath.Join(dlDir, outName))
			_ = os.RemoveAll(root)
			if hashErr != nil {
				return hashErr
			}
			ok := gotLen == payloadBytes && gotHash == wantHash
			if !ok {
				allOK = false
			}
			mibPerSec := (float64(payloadBytes) / miB) / elapsed.Seconds()
			tr := throughputRun{
				ElapsedSec:     elapsed.Seconds(),
				ThroughputMiBs: mibPerSec,
				IdleRSSMiB:     float64(idleMem.rssBytes) / miB,
				PeakRSSMiB:     float64(peakRSS.Load()) / miB,
				VmHWMMiB:       float64(peakHWM.Load()) / miB,
				SHA256OK:       ok,
			}
			runs = append(runs, tr)
			speeds = append(speeds, mibPerSec)
			elapsedVals = append(elapsedVals, tr.ElapsedSec)
			peakVals = append(peakVals, tr.PeakRSSMiB)
			hwmVals = append(hwmVals, tr.VmHWMMiB)
		}

		sum := throughputSummary{
			Scenario:         c.scenario,
			Engine:           c.engine,
			ConfigLabel:      c.label,
			PayloadMiB:       payloadBytes / miB,
			Connections:      c.connections,
			Runs:             cfg.runs,
			MedianMiBs:       median(speeds),
			MinMiBs:          slices.Min(speeds),
			MaxMiBs:          slices.Max(speeds),
			MedianElapsedSec: median(elapsedVals),
			MedianPeakRSSMiB: median(peakVals),
			MedianVmHWMMiB:   median(hwmVals),
			AllSHA256OK:      allOK,
			RawRuns:          runs,
		}
		report.Throughput = append(report.Throughput, sum)
		fmt.Printf("  %-8s [%-56s] median=%.1f MiB/s (%.2fs) | peakRSS=%.1f MiB | VmHWM=%.1f MiB | sha256=%v\n",
			sum.Engine, sum.ConfigLabel, sum.MedianMiBs, sum.MedianElapsedSec, sum.MedianPeakRSSMiB, sum.MedianVmHWMMiB, sum.AllSHA256OK)
	}
	fmt.Println()
	return nil
}

// --- Scenario C: Straggler Link Handling (Dynamic Range-Stealing) ---

func runStragglerSuite(cfg *benchConfig, report *benchReport) error {
	fmt.Println("--- [C] Straggler Connection Tail-Latency (64 MiB, 8 conns, 1st conn capped at 1 MiB/s) ---")
	const (
		payloadBytes int64 = 64 * miB
		conns              = 8
		slowRateBps  int64 = 1 * miB
	)
	spec := newFileSpec(707, payloadBytes, `"bench-straggler-64m"`)
	spec.slowFirstReq = true
	spec.slowRateBps = slowRateBps
	wantHash := spec.sha256Hex()
	srv := startBenchServer(map[string]*fileSpec{"/straggler-64m.bin": spec})
	defer srv.Close()

	client := &http.Client{Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()

	for _, engine := range []string{"kakera", "aria2c"} {
		var runs []stragglerRun
		var elapsedVals, speedVals, reqVals, ampVals []float64
		allOK := true
		label := "8 conns, 1st GET throttled to 1 MiB/s"

		for i := range cfg.multitaskRun {
			spec.reqCount.Store(0)
			spec.bytesServed.Store(0)

			root, err := makeTempDir(cfg, "bench-strag-*")
			if err != nil {
				return err
			}
			dlDir := filepath.Join(root, "dl")
			_ = os.MkdirAll(dlDir, 0o755)
			_ = os.MkdirAll(filepath.Join(root, "state"), 0o755)

			var d *daemonProc
			if engine == "kakera" {
				d, err = startKakeraOnPort(cfg.kakeraBin, dlDir, filepath.Join(root, "state"))
			} else {
				d, err = startAria2cOnPort(cfg.aria2cBin, dlDir)
			}
			if err != nil {
				_ = os.RemoveAll(root)
				return err
			}

			outName := fmt.Sprintf("strag-%d.bin", i)
			t0 := time.Now()
			gid, err := addURI(client, d.rpcURL(), srv.URL+"/straggler-64m.bin", map[string]any{
				"out":                       outName,
				"split":                     strconv.Itoa(conns),
				"max-connection-per-server": strconv.Itoa(conns),
				"min-split-size":            "1M",
			})
			if err == nil {
				_, err = waitComplete(client, d.rpcURL(), gid, 90*time.Second)
			}
			elapsed := time.Since(t0)
			_ = d.StopGracefully()

			if err != nil {
				_ = os.RemoveAll(root)
				return fmt.Errorf("straggler %s run %d: %w", engine, i+1, err)
			}
			gotHash, gotLen, hashErr := sha256File(filepath.Join(dlDir, outName))
			_ = os.RemoveAll(root)
			if hashErr != nil {
				return hashErr
			}
			ok := gotLen == payloadBytes && gotHash == wantHash
			if !ok {
				allOK = false
			}
			served := spec.bytesServed.Load()
			reqs := spec.reqCount.Load()
			ampPct := (float64(served-payloadBytes) / float64(payloadBytes)) * 100.0
			sr := stragglerRun{
				ElapsedSec:       elapsed.Seconds(),
				ThroughputMiBs:   (float64(payloadBytes) / miB) / elapsed.Seconds(),
				HTTPRequests:     reqs,
				HTTPBytesServed:  served,
				AmplificationPct: ampPct,
				SHA256OK:         ok,
			}
			runs = append(runs, sr)
			elapsedVals = append(elapsedVals, sr.ElapsedSec)
			speedVals = append(speedVals, sr.ThroughputMiBs)
			reqVals = append(reqVals, float64(reqs))
			ampVals = append(ampVals, ampPct)
		}

		sum := stragglerSummary{
			Engine:           engine,
			ConfigLabel:      label,
			PayloadMiB:       payloadBytes / miB,
			Connections:      conns,
			SlowConnRateKiBs: slowRateBps / kiB,
			Runs:             cfg.multitaskRun,
			MedianElapsedSec: median(elapsedVals),
			MedianMiBs:       median(speedVals),
			MedianRequests:   median(reqVals),
			MedianAmpPct:     median(ampVals),
			AllSHA256OK:      allOK,
			RawRuns:          runs,
		}
		report.Straggler = append(report.Straggler, sum)
		fmt.Printf("  %-8s median=%.2fs (%.1f MiB/s) | HTTP reqs=%.0f | overhead=%.1f%% | sha256=%v\n",
			sum.Engine, sum.MedianElapsedSec, sum.MedianMiBs, sum.MedianRequests, sum.MedianAmpPct, sum.AllSHA256OK)
	}
	fmt.Println()
	return nil
}

// --- Scenario D: Concurrent Multi-Task Throughput & Bounded Memory ---

func runMultiTaskSuite(cfg *benchConfig, report *benchReport) error {
	fmt.Println("--- [D] Multi-Task Concurrent Throughput & Peak RSS (4 x 128 MiB = 512 MiB, 16 conns each) ---")
	const (
		taskCount       = 4
		perTaskBytes    = 128 * miB
		connectionsEach = 16
		totalBytes      = taskCount * perTaskBytes
	)
	routes := make(map[string]*fileSpec, taskCount)
	hashes := make([]string, taskCount)
	for i := range taskCount {
		sp := newFileSpec(uint64(900+i), perTaskBytes, fmt.Sprintf(`"bench-mt-%d"`, i))
		routes[fmt.Sprintf("/mt-%d.bin", i)] = sp
		hashes[i] = sp.sha256Hex()
	}
	srv := startBenchServer(routes)
	defer srv.Close()

	type mtCase struct {
		engine string
		label  string
		start  func(root string) (*daemonProc, error)
	}
	cases := []mtCase{
		{
			engine: "kakera",
			label:  "4 concurrent tasks x 16 conns (shared 64M disk buffer)",
			start: func(root string) (*daemonProc, error) {
				return startKakeraOnPort(cfg.kakeraBin, filepath.Join(root, "dl"), filepath.Join(root, "state"), "--max-concurrent-downloads", "4")
			},
		},
		{
			engine: "aria2c",
			label:  "4 concurrent tasks x 16 conns (default 16M disk cache)",
			start: func(root string) (*daemonProc, error) {
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"), "--max-concurrent-downloads=4")
			},
		},
		{
			engine: "aria2c",
			label:  "4 concurrent tasks x 16 conns (--disk-cache=64M)",
			start: func(root string) (*daemonProc, error) {
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"), "--max-concurrent-downloads=4", "--disk-cache=64M")
			},
		},
	}

	client := &http.Client{Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()

	for _, c := range cases {
		var runs []throughputRun
		var speeds, elapsedVals, peakVals, hwmVals []float64
		allOK := true

		for r := range cfg.multitaskRun {
			root, err := makeTempDir(cfg, "bench-mt-*")
			if err != nil {
				return err
			}
			dlDir := filepath.Join(root, "dl")
			_ = os.MkdirAll(dlDir, 0o755)
			_ = os.MkdirAll(filepath.Join(root, "state"), 0o755)

			d, err := c.start(root)
			if err != nil {
				_ = os.RemoveAll(root)
				return err
			}
			time.Sleep(250 * time.Millisecond)
			idleMem, _ := readProcMem(d.PID())

			var peakRSS, peakHWM atomic.Int64
			peakRSS.Store(idleMem.rssBytes)
			peakHWM.Store(idleMem.hwmBytes)
			sampleCtx, cancelSample := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				samplePeakMem(sampleCtx, d.PID(), &peakRSS, &peakHWM)
			}()

			t0 := time.Now()
			gids := make([]string, taskCount)
			for i := range taskCount {
				gid, addErr := addURI(client, d.rpcURL(), srv.URL+fmt.Sprintf("/mt-%d.bin", i), map[string]any{
					"out":                       fmt.Sprintf("mt-%d-%d.bin", r, i),
					"split":                     strconv.Itoa(connectionsEach),
					"max-connection-per-server": strconv.Itoa(connectionsEach),
					"min-split-size":            "2M",
				})
				if addErr != nil {
					err = addErr
					break
				}
				gids[i] = gid
			}
			if err == nil {
				for _, gid := range gids {
					if _, wErr := waitComplete(client, d.rpcURL(), gid, 120*time.Second); wErr != nil {
						err = wErr
						break
					}
				}
			}
			elapsed := time.Since(t0)
			if m, mErr := readProcMem(d.PID()); mErr == nil {
				updateMax(&peakRSS, m.rssBytes)
				updateMax(&peakHWM, m.hwmBytes)
			}
			cancelSample()
			wg.Wait()
			_ = d.StopGracefully()

			if err != nil {
				_ = os.RemoveAll(root)
				return fmt.Errorf("multitask %s run %d: %w", c.engine, r+1, err)
			}

			ok := true
			for i := range taskCount {
				gotHash, gotLen, hErr := sha256File(filepath.Join(dlDir, fmt.Sprintf("mt-%d-%d.bin", r, i)))
				if hErr != nil || gotLen != perTaskBytes || gotHash != hashes[i] {
					ok = false
					break
				}
			}
			_ = os.RemoveAll(root)
			if !ok {
				allOK = false
			}
			tr := throughputRun{
				ElapsedSec:     elapsed.Seconds(),
				ThroughputMiBs: (float64(totalBytes) / miB) / elapsed.Seconds(),
				IdleRSSMiB:     float64(idleMem.rssBytes) / miB,
				PeakRSSMiB:     float64(peakRSS.Load()) / miB,
				VmHWMMiB:       float64(peakHWM.Load()) / miB,
				SHA256OK:       ok,
			}
			runs = append(runs, tr)
			speeds = append(speeds, tr.ThroughputMiBs)
			elapsedVals = append(elapsedVals, tr.ElapsedSec)
			peakVals = append(peakVals, tr.PeakRSSMiB)
			hwmVals = append(hwmVals, tr.VmHWMMiB)
		}

		sum := multiTaskSummary{
			Engine:           c.engine,
			ConfigLabel:      c.label,
			TaskCount:        taskCount,
			PerTaskMiB:       perTaskBytes / miB,
			ConnectionsEach:  connectionsEach,
			Runs:             cfg.multitaskRun,
			MedianMiBs:       median(speeds),
			MedianElapsedSec: median(elapsedVals),
			MedianPeakRSSMiB: median(peakVals),
			MedianVmHWMMiB:   median(hwmVals),
			AllSHA256OK:      allOK,
			RawRuns:          runs,
		}
		report.MultiTask = append(report.MultiTask, sum)
		fmt.Printf("  %-8s [%-56s] median=%.1f MiB/s (%.2fs) | peakRSS=%.1f MiB | VmHWM=%.1f MiB | sha256=%v\n",
			sum.Engine, sum.ConfigLabel, sum.MedianMiBs, sum.MedianElapsedSec, sum.MedianPeakRSSMiB, sum.MedianVmHWMMiB, sum.AllSHA256OK)
	}
	fmt.Println()
	return nil
}

// --- Scenario E: Abrupt Power-Loss / SIGKILL Crash Recovery ---

func runCrashSuite(cfg *benchConfig, report *benchReport) error {
	fmt.Println("--- [E] Abrupt SIGKILL Crash Recovery (64 MiB, killed mid-download after >=20% & >=2.5s) ---")
	const (
		payloadBytes int64 = 64 * miB
		throttleBps  int64 = 1 * miB // per-connection cap; 8 conns ~= 8 MiB/s -> ~8s total
	)
	spec := newFileSpec(303, payloadBytes, `"bench-crash-64m-v1"`)
	wantHash := spec.sha256Hex()
	srv := startBenchServer(map[string]*fileSpec{"/crash-64m.bin": spec})
	defer srv.Close()

	type crashCase struct {
		scenario string
		engine   string
		label    string
		start    func(root string) (*daemonProc, error)
		// aria2c with --input-file gets a NEW GID on restart, so we locate the active/complete task via tellActive/tellStopped.
		findTaskAfterRestart bool
	}

	cases := []crashCase{
		{
			scenario: "kakera-default",
			engine:   "kakera",
			label:    "default (SQLite WAL + atomic .part, zero extra flags)",
			start: func(root string) (*daemonProc, error) {
				return startKakeraOnPort(cfg.kakeraBin, filepath.Join(root, "dl"), filepath.Join(root, "state"))
			},
		},
		{
			scenario:             "aria2c-default-daemon",
			engine:               "aria2c",
			label:                "default RPC daemon (no --save-session, default 60s --auto-save-interval)",
			findTaskAfterRestart: true,
			start: func(root string) (*daemonProc, error) {
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"))
			},
		},
		{
			scenario:             "aria2c-tuned-1s-session",
			engine:               "aria2c",
			label:                "tuned (--save-session-interval=1 --auto-save-interval=1 --input-file)",
			findTaskAfterRestart: true,
			start: func(root string) (*daemonProc, error) {
				sess := filepath.Join(root, "aria2.session")
				if _, err := os.Stat(sess); errors.Is(err, os.ErrNotExist) {
					if wErr := os.WriteFile(sess, nil, 0o644); wErr != nil {
						return nil, wErr
					}
				}
				return startAria2cOnPort(cfg.aria2cBin, filepath.Join(root, "dl"),
					"--save-session="+sess,
					"--save-session-interval=1",
					"--auto-save-interval=1",
					"--input-file="+sess,
				)
			},
		},
	}

	client := &http.Client{Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()

	for _, c := range cases {
		var runs []crashRun
		var wastePcts, recSecs []float64
		autoRecCnt, dirtyCnt, shaOKCnt := 0, 0, 0

		for range cfg.crashRuns {
			spec.reqCount.Store(0)
			spec.bytesServed.Store(0)
			spec.throttleBps.Store(throttleBps)

			root, err := makeTempDir(cfg, "bench-crash-*")
			if err != nil {
				return err
			}
			dlDir := filepath.Join(root, "dl")
			_ = os.MkdirAll(dlDir, 0o755)
			_ = os.MkdirAll(filepath.Join(root, "state"), 0o755)

			d1, err := c.start(root)
			if err != nil {
				_ = os.RemoveAll(root)
				return err
			}

			gid, err := addURI(client, d1.rpcURL(), srv.URL+"/crash-64m.bin", map[string]any{
				"out":                       "crash.bin",
				"split":                     "8",
				"max-connection-per-server": "8",
				"min-split-size":            "2M",
			})
			if err != nil {
				d1.Kill()
				_ = os.RemoveAll(root)
				return err
			}

			killedAt, err := waitForCrashPoint(client, d1.rpcURL(), gid, payloadBytes)
			if err != nil {
				d1.Kill()
				_ = os.RemoveAll(root)
				return fmt.Errorf("%s waitForCrashPoint: %w", c.scenario, err)
			}

			// Abrupt SIGKILL simulating sudden power loss / OOM kill.
			d1.Kill()

			// Inspect on-disk artifacts immediately after crash.
			finalPath := filepath.Join(dlDir, "crash.bin")
			finalExposedDirty := false
			if _, statErr := os.Stat(finalPath); statErr == nil {
				h, sz, _ := sha256File(finalPath)
				if sz != payloadBytes || h != wantHash {
					finalExposedDirty = true
				}
			}
			var artifacts []string
			if entries, rdErr := os.ReadDir(dlDir); rdErr == nil {
				for _, e := range entries {
					artifacts = append(artifacts, e.Name())
				}
				slices.Sort(artifacts)
			}

			// Unthrottle server and restart daemon to observe recovery.
			spec.throttleBps.Store(0)
			tRestart := time.Now()
			d2, err := c.start(root)
			if err != nil {
				_ = os.RemoveAll(root)
				return fmt.Errorf("%s restart: %w", c.scenario, err)
			}

			var autoRecovered, shaOK bool
			var recElapsed time.Duration
			var note string

			if !c.findTaskAfterRestart {
				_, wErr := waitComplete(client, d2.rpcURL(), gid, 60*time.Second)
				recElapsed = time.Since(tRestart)
				if wErr == nil {
					autoRecovered = true
				} else {
					note = wErr.Error()
				}
			} else {
				recGID, found, fErr := findAnyTaskGID(client, d2.rpcURL(), 1500*time.Millisecond)
				if fErr != nil {
					note = fErr.Error()
				} else if !found {
					note = "no task present in daemon queue after restart"
					recElapsed = time.Since(tRestart)
				} else {
					_, wErr := waitComplete(client, d2.rpcURL(), recGID, 60*time.Second)
					recElapsed = time.Since(tRestart)
					if wErr == nil {
						autoRecovered = true
					} else {
						note = wErr.Error()
					}
				}
			}

			_ = d2.StopGracefully()

			if autoRecovered {
				gotHash, gotLen, hErr := sha256File(finalPath)
				if hErr == nil && gotLen == payloadBytes && gotHash == wantHash {
					shaOK = true
				}
			}
			_ = os.RemoveAll(root)

			totalServed := spec.bytesServed.Load()
			wasteBytes := max(totalServed-payloadBytes, 0)
			wasteMiB := float64(wasteBytes) / miB
			wastePct := (float64(wasteBytes) / float64(payloadBytes)) * 100.0

			cr := crashRun{
				KilledAtBytes:         killedAt,
				KilledAtPct:           (float64(killedAt) / float64(payloadBytes)) * 100.0,
				FinalPathExposedDirty: finalExposedDirty,
				PartOrCtrlFiles:       artifacts,
				AutoRecovered:         autoRecovered,
				RecoveryElapsedSec:    recElapsed.Seconds(),
				TotalHTTPBytesServed:  totalServed,
				RedownloadWasteMiB:    wasteMiB,
				RedownloadWastePct:    wastePct,
				SHA256OK:              shaOK,
				Note:                  note,
			}
			runs = append(runs, cr)
			if autoRecovered {
				autoRecCnt++
				wastePcts = append(wastePcts, wastePct)
				recSecs = append(recSecs, recElapsed.Seconds())
			}
			if finalExposedDirty {
				dirtyCnt++
			}
			if shaOK {
				shaOKCnt++
			}
		}

		sum := crashSummary{
			Scenario:              c.scenario,
			Engine:                c.engine,
			ConfigLabel:           c.label,
			PayloadMiB:            payloadBytes / miB,
			Runs:                  cfg.crashRuns,
			AutoRecoveredCount:    autoRecCnt,
			DirtyTargetExposedCnt: dirtyCnt,
			SHA256OKCount:         shaOKCnt,
			MedianWastePct:        medianOrNaN(wastePcts),
			MedianRecoverySec:     medianOrNaN(recSecs),
			RawRuns:               runs,
		}
		report.Crash = append(report.Crash, sum)
		fmt.Printf("  %-24s autoRecover=%d/%d | dirtyTargetExposed=%d/%d | sha256OK=%d/%d | medianWaste=%.2f%% | medianRec=%.2fs\n",
			sum.Scenario, sum.AutoRecoveredCount, sum.Runs, sum.DirtyTargetExposedCnt, sum.Runs, sum.SHA256OKCount, sum.Runs,
			sum.MedianWastePct, sum.MedianRecoverySec)
	}
	fmt.Println()
	return nil
}

func waitForCrashPoint(client *http.Client, rpcURL, gid string, totalSize int64) (int64, error) {
	started := time.Now()
	deadline := started.Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, err := tellStatus(client, rpcURL, gid)
		if err != nil {
			return 0, err
		}
		state, _ := st["status"].(string)
		if state == "complete" || state == "error" {
			return 0, fmt.Errorf("task ended prematurely with status=%s", state)
		}
		compStr, _ := st["completedLength"].(string)
		comp, _ := strconv.ParseInt(compStr, 10, 64)
		if comp >= (totalSize*20)/100 && time.Since(started) >= 2500*time.Millisecond {
			return comp, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 0, errors.New("timed out waiting for mid-download crash point")
}

func findAnyTaskGID(client *http.Client, rpcURL string, wait time.Duration) (string, bool, error) {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		for _, method := range []string{"aria2.tellActive", "aria2.tellWaiting", "aria2.tellStopped"} {
			var params []any
			if method != "aria2.tellActive" {
				params = []any{0, 10}
			} else {
				params = []any{}
			}
			raw, err := callRPC(client, rpcURL, method, params)
			if err != nil {
				return "", false, err
			}
			var items []map[string]any
			if err := json.Unmarshal(raw, &items); err != nil {
				return "", false, err
			}
			if len(items) > 0 {
				if gid, ok := items[0]["gid"].(string); ok && gid != "" {
					return gid, true, nil
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", false, nil
}

func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func medianOrNaN(vals []float64) float64 {
	if len(vals) == 0 {
		return -1
	}
	return median(vals)
}

func runSelfTest() error {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/tmp/bench-home",
		"KAKERA_COMPAT_ARIA2_ENABLED=false",
		"KAKERA_COMPAT_ARIA2_PATH_PREFIX=/compat/aria2",
		"KAKERA_COMPAT_ARIA2_SECRET=leaked-secret",
		"KAKERA_COMPAT_QBITTORRENT_PATH_PREFIX=/jsonrpc",
		"KAKERA_DISK_BUFFER_BUDGET=8M",
		"kakera_tls_cert=/tmp/cert.pem",
	}
	got := buildKakeraDaemonEnv(base, []string{
		"KAKERA_DISK_BUFFER_BUDGET=16M",
		"KAKERA_COMPAT_ARIA2_ENABLED=true",
		"PATH=/custom/bin",
	})
	want := map[string]string{
		"PATH":                            "/custom/bin",
		"HOME":                            "/tmp/bench-home",
		"KAKERA_COMPAT_ARIA2_ENABLED":     "true",
		"KAKERA_COMPAT_ARIA2_PATH_PREFIX": "",
		"KAKERA_DISK_BUFFER_BUDGET":       "16M",
	}
	seen := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			return fmt.Errorf("self-test: malformed env entry %q", entry)
		}
		lk := strings.ToLower(k)
		if _, dup := seen[lk]; dup {
			return fmt.Errorf("self-test: duplicate env key %q in %v", k, got)
		}
		seen[lk] = v
	}
	if len(seen) != len(want) {
		return fmt.Errorf("self-test: env len=%d (%v), want %d (%v)", len(seen), got, len(want), want)
	}
	for k, wv := range want {
		if gv, ok := seen[strings.ToLower(k)]; !ok || gv != wv {
			return fmt.Errorf("self-test: env[%s]=%q (present=%v), want %q", k, gv, ok, wv)
		}
	}
	return nil
}
