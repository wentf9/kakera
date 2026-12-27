package bt

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock(t time.Time) *manualClock {
	return &manualClock{now: t}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *manualClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func (c *manualClock) NewTimer(time.Duration) ports.Timer { return nil }
func (c *manualClock) Sleep(context.Context, time.Duration) error {
	return nil
}

func TestEWMAMeter_SmoothNoZeroDropsObserverFreeAndDecay(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero ewmaMeter
	if zero.IsValid() || zero.RateAt(time.Now()) != 0 {
		t.Fatalf("zero ewmaMeter must be fail-closed: valid=%v rate=%d", zero.IsValid(), zero.RateAt(time.Now()))
	}

	clk := newManualClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	m := newEWMAMeter(clk, defaultSpeedWindow)
	if !m.IsValid() {
		t.Fatal("newEWMAMeter should be valid")
	}

	const burstBytes = int64(1600 * 1024)
	const wantAvg = int64(4 * 1024 * 1024)
	for tick := 1; tick <= 50; tick++ {
		now := clk.Advance(200 * time.Millisecond)
		if tick%2 == 1 {
			m.AddAt(now, burstBytes)
		}
		rate := m.RateAt(now)
		rate1ms := m.RateAt(now.Add(time.Millisecond))
		if rate <= 0 || rate1ms <= 0 {
			t.Fatalf("tick %d: bursty BT traffic falsely dropped to zero (rate=%d, rate1ms=%d)", tick, rate, rate1ms)
		}
		if tick >= 25 {
			if rate < 2_500_000 || rate > 5_500_000 {
				t.Fatalf("tick %d: smoothed rate = %d B/s, expected stable band around %d B/s", tick, rate, wantAvg)
			}
		}
	}

	past := clk.Now().Add(-5 * time.Second)
	m.AddAt(past, 64*1024)
	if r := m.RateAt(past); r <= 0 {
		t.Fatalf("backward clock read returned non-positive rate %d", r)
	}

	stalledAt := clk.Advance(60 * time.Second)
	if r := m.RateAt(stalledAt); r != 0 {
		t.Fatalf("rate after 60s stall = %d, want 0", r)
	}
}

func TestScopedStorage_ConcurrentRLockWriteAtReadAtAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	seedDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(seed): %v", err)
	}
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(dl): %v", err)
	}

	const (
		numPieces = 16
		pieceLen  = 32 * 1024
		totalLen  = numPieces * pieceLen
	)
	payload := make([]byte, totalLen)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}

	built := buildTestTorrent(t, sfs, seedDir, "concurrent.bin", []seedFileSpec{{relPath: "concurrent.bin", data: payload}}, pieceLen, "", false)
	info := built.info
	layout, err := buildTorrentLayout(&info, option.EffectiveTaskOptions{}, nil, DefaultPartSuffix, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	st := newScopedTorrentStorage(context.Background(), sfs, dir, dir, layout, false, nil)
	defer func() { _ = st.Close() }()

	torImpl, err := st.OpenTorrent(context.Background(), &info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}

	if err := runConcurrentPieceWriteAndVerify(torImpl, &info, payload, numPieces, pieceLen); err != nil {
		t.Fatalf("concurrent WriteAt/ReadAt failed: %v", err)
	}

	if err := st.SyncAndCloseWriters(); err != nil {
		t.Fatalf("SyncAndCloseWriters: %v", err)
	}
	checkBuf := make([]byte, pieceLen)
	if nr, rErr := torImpl.Piece(info.Piece(numPieces-1)).ReadAt(checkBuf, 0); rErr != nil || nr != pieceLen {
		t.Fatalf("ReadAt after SyncAndCloseWriters = (%d, %v)", nr, rErr)
	}
	if !bytes.Equal(checkBuf, payload[(numPieces-1)*pieceLen:]) {
		t.Fatal("tail piece data mismatch after SyncAndCloseWriters")
	}

	if dir.Flavor() == pathalg.LocalPathFlavorInvalid {
		t.Fatal("invalid test dir flavor")
	}
}

func runConcurrentPieceWriteAndVerify(
	torImpl storage.TorrentImpl,
	info *metainfo.Info,
	payload []byte,
	numPieces int,
	pieceLen int,
) error {
	return conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for pIdx := range numPieces {
			pi := pIdx
			if gErr := n.Go(func(_ context.Context) error {
				return writeAndVerifyPiece(torImpl.Piece(info.Piece(pi)), payload[pi*pieceLen:(pi+1)*pieceLen])
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
}

func writeAndVerifyPiece(p storage.PieceImpl, chunk []byte) error {
	half := len(chunk) / 2
	if nw, err := p.WriteAt(chunk[:half], 0); err != nil || nw != half {
		return errors.New("first half write failed")
	}
	if nw, err := p.WriteAt(chunk[half:], int64(half)); err != nil || nw != len(chunk)-half {
		return errors.New("second half write failed")
	}
	buf := make([]byte, len(chunk))
	if nr, err := p.ReadAt(buf, 0); err != nil || nr != len(chunk) {
		return errors.New("concurrent read failed")
	}
	if !bytes.Equal(buf, chunk) {
		return errors.New("data mismatch on concurrent read")
	}
	return p.MarkComplete()
}
