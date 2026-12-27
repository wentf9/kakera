package sys_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestRealClock_TCK(t *testing.T) {
	defer goleak.VerifyNone(t)
	tck.RunClockAndLimiterSuite(t, tck.ClockFactory{
		NewClock: func(_ *testing.T) (ports.Clock, func(time.Duration)) {
			return sys.NewRealClock(), nil
		},
	})
}

func TestRealClock_NilContextRejected(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := sys.NewRealClock()
	var nilCtx context.Context
	if err := clk.Sleep(nilCtx, time.Millisecond); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Sleep(nil) = %v, want ErrInvalidArgument", err)
	}
}

func TestCryptoEntropy(t *testing.T) {
	defer goleak.VerifyNone(t)
	ent := sys.NewCryptoEntropy()
	buf1 := make([]byte, 32)
	buf2 := make([]byte, 32)
	if _, err := io.ReadFull(ent, buf1); err != nil {
		t.Fatalf("ReadFull(buf1): %v", err)
	}
	if _, err := io.ReadFull(ent, buf2); err != nil {
		t.Fatalf("ReadFull(buf2): %v", err)
	}
	if bytes.Equal(buf1, buf2) {
		t.Fatalf("two 32-byte random reads collided: %x", buf1)
	}
	allZero := make([]byte, 32)
	if bytes.Equal(buf1, allZero) {
		t.Fatal("random read returned all zeros")
	}
}

func TestSystemEnv(t *testing.T) {
	defer goleak.VerifyNone(t)
	const key = "KAKERA_SYS_TEST_ENV_KEY"
	t.Setenv(key, "hello-world")
	env := sys.NewSystemEnv()

	val, ok := env.LookupEnv(key)
	if !ok || val != "hello-world" {
		t.Fatalf("LookupEnv(%q) = (%q, %v), want (hello-world, true)", key, val, ok)
	}
	if _, ok := env.LookupEnv("KAKERA_SYS_TEST_ENV_MISSING_KEY_9999"); ok {
		t.Fatal("LookupEnv on unset key returned ok=true")
	}
	wantEntry := key + "=hello-world"
	if !slices.Contains(env.Environ(), wantEntry) {
		t.Fatalf("Environ() missing %q", wantEntry)
	}
}

func TestSystemDNSResolver(t *testing.T) {
	defer goleak.VerifyNone(t)
	res := sys.NewSystemDNSResolver()

	addrs, err := res.LookupIPAddr(context.Background(), "127.0.0.1")
	if err != nil {
		t.Fatalf("LookupIPAddr(127.0.0.1): %v", err)
	}
	wantV4 := netip.MustParseAddr("127.0.0.1")
	if !slices.Contains(addrs, wantV4) {
		t.Fatalf("LookupIPAddr(127.0.0.1) = %v, want %v", addrs, wantV4)
	}

	addrsV6, err := res.LookupIPAddr(context.Background(), "::1")
	if err != nil {
		t.Fatalf("LookupIPAddr(::1): %v", err)
	}
	wantV6 := netip.MustParseAddr("::1")
	if !slices.Contains(addrsV6, wantV6) {
		t.Fatalf("LookupIPAddr(::1) = %v, want %v", addrsV6, wantV6)
	}

	var nilCtx context.Context
	if _, err := res.LookupIPAddr(nilCtx, "127.0.0.1"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("LookupIPAddr(nilCtx) = %v, want ErrInvalidArgument", err)
	}
	if _, err := res.LookupIPAddr(context.Background(), ""); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("LookupIPAddr(empty) = %v, want ErrInvalidArgument", err)
	}
	if _, err := res.LookupIPAddr(context.Background(), "host\r\nInjected"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("LookupIPAddr(CRLF) = %v, want ErrInvalidArgument", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = res.LookupIPAddr(canceledCtx, "nonexistent.invalid")
	if err == nil {
		t.Fatal("expected error for canceled DNS lookup")
	}

	_, err = res.LookupIPAddr(canceledCtx, "https://alice:topsecretpw@nonexistent.invalid/path")
	if err == nil {
		t.Fatal("expected error for credential-bearing host lookup")
	}
	if strings.Contains(err.Error(), "topsecretpw") {
		t.Fatalf("DNS error leaked secret: %v", err)
	}
}

func TestTerminationSignals(t *testing.T) {
	defer goleak.VerifyNone(t)
	sigs := sys.TerminationSignals()
	if !slices.Contains(sigs, os.Interrupt) {
		t.Fatalf("TerminationSignals() = %v, must include os.Interrupt", sigs)
	}
	if runtime.GOOS != "windows" && len(sigs) < 2 {
		t.Fatalf("TerminationSignals() on %s = %v, want SIGTERM and SIGINT", runtime.GOOS, sigs)
	}
}
