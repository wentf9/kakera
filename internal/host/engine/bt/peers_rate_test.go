package bt

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
)

func TestPeerTracker_EWMADownloadAndUploadRates(t *testing.T) {
	pt := newPeerTracker()
	pc := new(torrent.PeerConn)
	pt.onPeerAdded(pc)

	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	// Simulate steady 256 KiB/s download from peer and 64 KiB/s upload to peer
	// even when anacrolix's LastWriteUploadRate is 0 (wiped by control frames)
	// and DownloadRate reports a stale bogus value.
	var st torrent.PeerStats
	st.DownloadRate = 9_999_999
	st.LastWriteUploadRate = 0

	var lastDL, lastUL int64
	var amChoking bool
	for step := 1; step <= 10; step++ {
		st.BytesReadUsefulData.Add(256 << 10)
		st.BytesWrittenData.Add(64 << 10)
		amChoking, _, lastDL, lastUL = pt.samplePeer(pc, st, t0.Add(time.Duration(step)*time.Second), true)
	}
	if amChoking {
		t.Fatal("amChoking = true after uploading data, want false")
	}
	// EWMA should track actual ~256 KiB/s download (NOT stale 9_999_999) and ~64 KiB/s upload (NOT 0).
	if lastDL < (200<<10) || lastDL > (320<<10) {
		t.Fatalf("steady download EWMA = %d B/s, want ~256 KiB/s", lastDL)
	}
	if lastUL < (48<<10) || lastUL > (80<<10) {
		t.Fatalf("steady upload EWMA = %d B/s, want ~64 KiB/s (independent of LastWriteUploadRate=0)", lastUL)
	}

	// When peer stalls / chokes us (no further BytesReadUsefulData), DownloadSpeed must decay to 0
	// rather than staying frozen at anacrolix's lifetime average st.DownloadRate.
	_, _, stalledDL, stalledUL := pt.samplePeer(pc, st, t0.Add(30*time.Second), true)
	if stalledDL != 0 {
		t.Fatalf("stalled peer DownloadSpeed = %d, want 0 after idle window", stalledDL)
	}
	if stalledUL != 0 {
		t.Fatalf("stalled peer UploadSpeed = %d, want 0 after idle window", stalledUL)
	}

	// When downloading=false (seeding/finalizing), DownloadSpeed must zero immediately
	// while UploadSpeed continues tracking live uploaded bytes.
	st.BytesReadUsefulData.Add(512 << 10)
	st.BytesWrittenData.Add(128 << 10)
	_, _, dlSeed, ulSeed := pt.samplePeer(pc, st, t0.Add(31*time.Second), false)
	if dlSeed != 0 {
		t.Fatalf("seeding DownloadSpeed = %d, want 0", dlSeed)
	}
	if ulSeed <= 0 {
		t.Fatalf("seeding UploadSpeed = %d, want > 0", ulSeed)
	}

	// After onPeerClosed removes pc, a racy samplePeer must NOT re-insert pc (zero map leak).
	pt.onPeerClosed(pc)
	_, _, dlClosed, ulClosed := pt.samplePeer(pc, st, t0.Add(32*time.Second), true)
	if dlClosed != 0 || ulClosed != 0 {
		t.Fatalf("closed peer sample = (%d, %d), want (0, 0)", dlClosed, ulClosed)
	}
	pt.mu.RLock()
	remaining := len(pt.states)
	pt.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("peerTracker.states leaked %d entries after onPeerClosed + racy samplePeer", remaining)
	}
}

func TestPeerTracker_OutOfOrderSampleDoesNotDoubleCount(t *testing.T) {
	pt := newPeerTracker()
	pc := new(torrent.PeerConn)
	pt.onPeerAdded(pc)

	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	// Simulate an initial burst of 1 MiB down / 512 KiB up, then traffic stops completely.
	var staleSt, freshSt torrent.PeerStats
	staleSt.BytesReadUsefulData.Add(256 << 10)
	staleSt.BytesWrittenData.Add(128 << 10)

	freshSt.BytesReadUsefulData.Add(1 << 20)
	freshSt.BytesWrittenData.Add(512 << 10)

	_, _, _, _ = pt.samplePeer(pc, freshSt, t0.Add(1*time.Second), true)

	// After idle decay to 0, a stale concurrent snapshot (smaller cumulative counters read before pt.mu.Lock)
	// arrives out-of-order, followed by the latest unchanged counters. Neither counter may rewind or double-count.
	_, _, dlIdle, ulIdle := pt.samplePeer(pc, freshSt, t0.Add(25*time.Second), true)
	if dlIdle != 0 || ulIdle != 0 {
		t.Fatalf("precondition idle rates = (%d, %d), want (0, 0)", dlIdle, ulIdle)
	}

	_, _, dlStale, ulStale := pt.samplePeer(pc, staleSt, t0.Add(26*time.Second), true)
	if dlStale != 0 || ulStale != 0 {
		t.Fatalf("out-of-order stale sample rates = (%d, %d), want (0, 0)", dlStale, ulStale)
	}

	_, _, dlAfterStale, ulAfterStale := pt.samplePeer(pc, freshSt, t0.Add(27*time.Second), true)
	if dlAfterStale != 0 || ulAfterStale != 0 {
		t.Fatalf("unchanged fresh sample after stale sample double-counted rates = (%d, %d), want (0, 0)", dlAfterStale, ulAfterStale)
	}

	// Same monotonic high-water guard when downloading=false receives a stale smaller readBytes.
	_, _, _, _ = pt.samplePeer(pc, staleSt, t0.Add(28*time.Second), false)
	_, _, dlAfterNotDownloading, _ := pt.samplePeer(pc, freshSt, t0.Add(29*time.Second), true)
	if dlAfterNotDownloading != 0 {
		t.Fatalf("stale !downloading sample rewound lastReadBytes and caused phantom dlSpeed=%d, want 0", dlAfterNotDownloading)
	}
}

func TestBT_PeersReportLiveUploadAndDownloadRates(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(1<<20, 0xA7)
	built := buildTestTorrent(t, fs, seedDir, "peer-rates.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	// Start a Kakera BT seeder session (so we exercise Kakera's own peerTracker on upload!).
	seederEng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine(seeder): %v", err)
	}
	defer func() { _ = seederEng.Close() }()

	dest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), "peer-rates.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	seedTask := makeTestBTTask(t, seedDir, algebraic.None[pathalgDirAlias](), task.StateSeeding, built.metaBlob, nil)
	seedTask.Progress.TotalLength = int64(len(payload))
	seedTask.Progress.CompletedLength = int64(len(payload))
	seedTask.Files = []task.TaskFile{{
		Index:           0,
		RelPath:         dest,
		Length:          int64(len(payload)),
		CompletedLength: int64(len(payload)),
		Selected:        true,
	}}
	seedOpts := defaultTestEffectiveOptions()
	seedOpts.SeedRatio = 0
	seedOpts.SeedTime = option.SeedTimeUnlimited()
	seedCB := newRecordingCallbacks(fs, seedDir, seedDir, true)
	seedSess, err := seederEng.Start(context.Background(), seedTask, seedOpts, seedCB)
	if err != nil {
		t.Fatalf("seederEng.Start: %v", err)
	}
	seedCB.bindSession(seedSess)
	defer func() { _ = seedSess.Cancel(context.Background()) }()

	// Start a Kakera BT leecher session downloading from the Kakera seeder via loopback tracker.
	// Throttle leecher download slightly so transfer spans multiple ticks for steady EWMA sampling.
	leechEng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine(leecher): %v", err)
	}
	defer func() { _ = leechEng.Close() }()

	leechTask := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	leechOpts := defaultTestEffectiveOptions()
	dlCap, err := option.NewByteRate(512 << 10)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	leechOpts.MaxDownloadLimit = dlCap
	leechOpts.SeedRatio = 0
	leechOpts.SeedTime = option.SeedTimeUnlimited()
	leechCB := newRecordingCallbacks(fs, dlDir, dlDir, true)
	leechSess, err := leechEng.Start(context.Background(), leechTask, leechOpts, leechCB)
	if err != nil {
		t.Fatalf("leechEng.Start: %v", err)
	}
	leechCB.bindSession(leechSess)
	defer func() { _ = leechSess.Cancel(context.Background()) }()

	var (
		mu             sync.Mutex
		sawSeederPeerU bool
		sawLeechPeerD  bool
	)
	waitCondition(t, 15*time.Second, "seeder Peers().UploadSpeed > 0 and leecher Peers().DownloadSpeed > 0", func() bool {
		for _, p := range seedSess.Peers() {
			if p.UploadSpeed > 0 {
				mu.Lock()
				sawSeederPeerU = true
				mu.Unlock()
			}
		}
		for _, p := range leechSess.Peers() {
			if p.DownloadSpeed > 0 {
				mu.Lock()
				sawLeechPeerD = true
				mu.Unlock()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		return sawSeederPeerU && sawLeechPeerD
	})

	leechCB.waitCompleted(t, 1, 15*time.Second)
}
