package engine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
)

type trackerTestBTEngine struct {
	mu          sync.Mutex
	trackers    []ports.TrackerInfo
	reannCalls  int
	reannErr    error
	failLiveCap bool
}

func (*trackerTestBTEngine) Protocol() task.Protocol { return task.ProtocolBitTorrent }

func (*trackerTestBTEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), "magnet:")
}

func (e *trackerTestBTEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	cb.OnStateHint(task.StateActive)
	e.mu.Lock()
	noCap := e.failLiveCap
	e.mu.Unlock()
	if noCap {
		return &trackerTestPlainSession{}, nil
	}
	return &trackerTestLiveSession{eng: e}, nil
}

type trackerTestPlainSession struct{}

func (*trackerTestPlainSession) Pause(context.Context) error             { return nil }
func (*trackerTestPlainSession) Cancel(context.Context) error            { return nil }
func (*trackerTestPlainSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (*trackerTestPlainSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	return task.TaskProgress{}, task.TaskLiveMetrics{}
}
func (*trackerTestPlainSession) Peers() []ports.PeerInfo           { return nil }
func (*trackerTestPlainSession) OnFinalized([]task.TaskFile) error { return nil }

type trackerTestLiveSession struct {
	trackerTestPlainSession
	eng *trackerTestBTEngine
}

func (s *trackerTestLiveSession) Trackers() []ports.TrackerInfo {
	s.eng.mu.Lock()
	defer s.eng.mu.Unlock()
	return slices.Clone(s.eng.trackers)
}

func (s *trackerTestLiveSession) Reannounce(context.Context) error {
	s.eng.mu.Lock()
	defer s.eng.mu.Unlock()
	s.eng.reannCalls++
	return s.eng.reannErr
}

func makeEngineTestTorrent(name, announce string) []byte {
	pieces := strings.Repeat("b", 20)
	info := fmt.Sprintf("d6:lengthi1024e4:name%d:%s12:piece lengthi1024e6:pieces20:%se", len(name), name, pieces)
	return fmt.Appendf(nil, "d8:announce%d:%s4:info%se", len(announce), announce, info)
}

func TestTasksFacade_TrackersAndReannounce(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		assertZeroTrackerFacadeFailClosed(t, ctx)

		h := newTestHarness(t, 4270)
		btEng := &trackerTestBTEngine{
			trackers: []ports.TrackerInfo{
				{
					URL:             "https://pt.example.com/announce?passkey=engsecret123",
					Tier:            0,
					Status:          engine.TrackerStatusWorking,
					NumPeers:        10,
					NumSeeds:        6,
					NumLeeches:      2,
					NumDownloaded:   -1,
					Message:         "announced ok",
					LastAnnounceAt:  h.clk.Now(),
					NextAnnounceAt:  h.clk.Now().Add(15 * time.Minute),
					AnnounceSuccess: true,
				},
			},
		}
		cfg := h.baseConfig()
		cfg.ExtraEngines = []ports.ProtocolEngine{btEng}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		assertFacadeNonBTAndPausedTrackers(t, ctx, eng)
		liveID := assertFacadeLiveTrackersAndReannounce(t, ctx, eng, h, btEng)

		if err := eng.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().Trackers(ctx, liveID); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed Trackers err = %v, want ErrEngineClosed", err)
		}
		if err := eng.Tasks().Reannounce(ctx, liveID); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed Reannounce err = %v, want ErrEngineClosed", err)
		}
	})
}

func assertZeroTrackerFacadeFailClosed(t *testing.T, ctx context.Context) {
	t.Helper()
	var zero engine.TasksFacade
	var badID task.TaskID
	if _, err := zero.Trackers(ctx, badID); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero Trackers err = %v, want ErrEngineClosed", err)
	}
	if err := zero.Reannounce(ctx, badID); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero Reannounce err = %v, want ErrEngineClosed", err)
	}
	if len(engine.AllTrackerStatuses()) != 5 {
		t.Fatalf("AllTrackerStatuses len = %d, want 5", len(engine.AllTrackerStatuses()))
	}
}

func assertFacadeNonBTAndPausedTrackers(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	var badID task.TaskID
	if _, err := eng.Tasks().Trackers(ctx, badID); !errors.Is(err, engine.ErrInvalidTaskID) {
		t.Fatalf("invalid id Trackers err = %v, want ErrInvalidTaskID", err)
	}
	if err := eng.Tasks().Reannounce(ctx, badID); !errors.Is(err, engine.ErrInvalidTaskID) {
		t.Fatalf("invalid id Reannounce err = %v, want ErrInvalidTaskID", err)
	}

	httpTask, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:   []string{"https://example.com/data.bin"},
		Paused: true,
	})
	if err != nil {
		t.Fatalf("AddURI http: %v", err)
	}
	trHTTP, err := eng.Tasks().Trackers(ctx, httpTask.ID)
	if err != nil || trHTTP == nil || len(trHTTP) != 0 {
		t.Fatalf("Trackers(http) = (%#v, %v), want empty slice nil err", trHTTP, err)
	}
	if err := eng.Tasks().Reannounce(ctx, httpTask.ID); !errors.Is(err, engine.ErrUnsupportedProtocol) {
		t.Fatalf("Reannounce(http) err = %v, want ErrUnsupportedProtocol", err)
	}

	pausedTor, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
		MetaBlob: makeEngineTestTorrent("sample.mkv", "https://pt.example.com/announce?passkey=pausedsecret999"),
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddTorrent paused: %v", err)
	}
	trPaused, err := eng.Tasks().Trackers(ctx, pausedTor.ID)
	if err != nil || len(trPaused) != 1 {
		t.Fatalf("Trackers(paused) = (%+v, %v), want 1 tracker", trPaused, err)
	}
	if trPaused[0].Status != engine.TrackerStatusDisabled || strings.Contains(trPaused[0].URL, "pausedsecret999") {
		t.Fatalf("unexpected paused tracker: %+v", trPaused[0])
	}
	if err := eng.Tasks().Reannounce(ctx, pausedTor.ID); !errors.Is(err, engine.ErrIllegalState) {
		t.Fatalf("Reannounce(paused) err = %v, want ErrIllegalState", err)
	}
}

func assertFacadeLiveTrackersAndReannounce(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	h *testHarness,
	btEng *trackerTestBTEngine,
) task.TaskID {
	t.Helper()
	liveBT, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	})
	if err != nil {
		t.Fatalf("AddURI liveBT: %v", err)
	}
	waitTaskState(t, eng, h.clk, liveBT.ID, task.StateActive)

	trLive, err := eng.Tasks().Trackers(ctx, liveBT.ID)
	if err != nil || len(trLive) != 1 {
		t.Fatalf("Trackers(live) = (%+v, %v), want 1 tracker", trLive, err)
	}
	if trLive[0].Status != engine.TrackerStatusWorking || trLive[0].NumSeeds != 6 || strings.Contains(trLive[0].URL, "engsecret123") {
		t.Fatalf("unexpected live tracker: %+v", trLive[0])
	}
	if err := eng.Tasks().Reannounce(ctx, liveBT.ID); err != nil {
		t.Fatalf("Reannounce(live) err = %v, want nil", err)
	}
	btEng.mu.Lock()
	calls := btEng.reannCalls
	btEng.mu.Unlock()
	if calls != 1 {
		t.Fatalf("reannCalls = %d, want 1", calls)
	}

	ih, err := task.ParseInfoHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	found, err := eng.Tasks().FindByInfoHash(ctx, ih)
	if err != nil || len(found) != 1 || found[0].ID != liveBT.ID {
		t.Fatalf("FindByInfoHash = (%+v, %v), want [%s]", found, err, liveBT.ID)
	}
	return liveBT.ID
}
