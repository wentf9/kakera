package tck

import (
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"go.uber.org/goleak"
)

const DefaultWaitBudget = 30 * time.Second

const pacerTickInterval = time.Millisecond

type Bubble func(t *testing.T, body func(t *testing.T))

type Pacer struct {
	Tick   func()
	Budget time.Duration
}

func (p Pacer) budget() time.Duration {
	if p.Budget > 0 {
		return p.Budget
	}
	return DefaultWaitBudget
}

func await(t *testing.T, p Pacer, done <-chan struct{}, what string) {
	t.Helper()
	safety := time.NewTimer(p.budget())
	defer safety.Stop()
	if p.Tick == nil {
		select {
		case <-done:
		case <-safety.C:
			t.Fatalf("tck: timed out after %v waiting for %s", p.budget(), what)
		}
		return
	}
	tick := time.NewTicker(pacerTickInterval)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-safety.C:
			t.Fatalf("tck: timed out after %v waiting for %s", p.budget(), what)
		case <-tick.C:
			p.Tick()
		}
	}
}

// leakCheck must run before fixture setup because t.Cleanup is LIFO, ensuring fixture teardown finishes before goleak.VerifyNone.
func leakCheck(t *testing.T) {
	t.Helper()
	opt := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, opt) })
}

func runCase(t *testing.T, bubble Bubble, name string, body func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		leakCheck(t)
		if bubble != nil {
			bubble(t, body)
			return
		}
		body(t)
	})
}

func DeterministicPayload(seed uint64, size int) []byte {
	if size <= 0 {
		return []byte{}
	}
	out := make([]byte, size)
	state := seed
	for i := 0; i < size; i += 8 {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z ^= z >> 31
		for j := 0; j < 8 && i+j < size; j++ {
			out[i+j] = byte(z >> (8 * j))
		}
	}
	return out
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func HostLocalPathFlavor() pathalg.LocalPathFlavor {
	if runtime.GOOS == "windows" {
		return pathalg.LocalPathFlavorWindows
	}
	return pathalg.LocalPathFlavorPOSIX
}

func oppositeFlavor(f pathalg.LocalPathFlavor) pathalg.LocalPathFlavor {
	if f == pathalg.LocalPathFlavorWindows {
		return pathalg.LocalPathFlavorPOSIX
	}
	return pathalg.LocalPathFlavorWindows
}

func flavorSep(f pathalg.LocalPathFlavor) string {
	if f == pathalg.LocalPathFlavorWindows {
		return `\`
	}
	return "/"
}

func mustDir(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		t.Fatalf("tck: ParseLocalDirFor(%q, %v): %v", raw, flavor, err)
	}
	return d
}

func mustDest(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("tck: ParseLocalRootedDestFor(%q, %v): %v", raw, flavor, err)
	}
	return d
}

func childDir(t *testing.T, parent pathalg.LocalDir, parts ...string) pathalg.LocalDir {
	t.Helper()
	sep := flavorSep(parent.Flavor())
	raw := strings.TrimRight(parent.Raw(), sep) + sep + strings.Join(parts, sep)
	return mustDir(t, raw, parent.Flavor())
}

func foreignDir(t *testing.T, f pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	other := oppositeFlavor(f)
	if other == pathalg.LocalPathFlavorWindows {
		return mustDir(t, `C:\tck-flavor-mismatch`, other)
	}
	return mustDir(t, "/tck-flavor-mismatch", other)
}
