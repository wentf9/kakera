package dash

import (
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"testing"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/sys"
)

func newTCKServer(t *testing.T) (*httptest.Server, chan struct{}) {
	t.Helper()
	blockCh := make(chan struct{})
	segData := deterministicBytes(91, 4096)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/ok.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000"><BaseURL>seg0.mp4</BaseURL></Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/seg0.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(segData) })
	mux.HandleFunc("/slow.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000"><BaseURL>slow.mp4</BaseURL></Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/slow.mp4", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/missing.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusNotFound)
	})

	srv := httptest.NewServer(mux)
	srv.Config.SetKeepAlivesEnabled(false)
	return srv, blockCh
}

func TestDASH_ProtocolEngineTCK(t *testing.T) {
	tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
		NewCase: func(t *testing.T) tck.ProtocolEngineCase {
			t.Helper()
			srv, blockCh := newTCKServer(t)
			fs := osfs.NewScopedFS()
			fetcher := newLoopbackRangeFetcher(srv)
			eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			t.Cleanup(func() {
				close(blockCh)
				_ = eng.Close()
				fetcher.Close()
				srv.Close()
			})

			return tck.ProtocolEngineCase{
				Engine: eng,
				ValidURIs: []string{
					srv.URL + "/ok.mpd",
					"dash+" + srv.URL + "/stream",
					"https://example.com/vod/manifest.MPD?sig=1",
				},
				InvalidURIs: []string{
					"http://example.com/file.mp4",
					"http://example.com/index.m3u8",
					"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
				},
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeDASHTask(t, "0000000000000301", mustLocalDir(t, t.TempDir()), []string{srv.URL + "/ok.mpd"}),
						defaultTestEffectiveOptions()
				},
				LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeDASHTask(t, "0000000000000302", mustLocalDir(t, t.TempDir()), []string{srv.URL + "/slow.mpd"}),
						defaultTestEffectiveOptions()
				},
				FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeDASHTask(t, "0000000000000303", mustLocalDir(t, t.TempDir()), []string{srv.URL + "/missing.mpd"}),
						defaultTestEffectiveOptions()
				},
			}
		},
	})
}

func TestDASH_OptionalAndGlobalLimiterTCK(t *testing.T) {
	tck.RunOptionalProtocolEngineSuite(t, tck.OptionalProtocolEngineFactory{
		NewCase: func(t *testing.T) tck.OptionalProtocolEngineCase {
			t.Helper()
			srv, blockCh := newTCKServer(t)
			fs := osfs.NewScopedFS()
			fetcher := newLoopbackRangeFetcher(srv)
			eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			t.Cleanup(func() {
				close(blockCh)
				_ = eng.Close()
				fetcher.Close()
				srv.Close()
			})
			return tck.OptionalProtocolEngineCase{
				Engine:     eng,
				Optional:   eng,
				SetEnabled: eng.SetEnabled,
			}
		},
	})

	tck.RunGlobalDownloadLimiterAwareEngineSuite(t, tck.GlobalDownloadLimiterEngineFactory{
		NewCase: func(t *testing.T) tck.GlobalDownloadLimiterEngineCase {
			t.Helper()
			srv, blockCh := newTCKServer(t)
			fs := osfs.NewScopedFS()
			fetcher := newLoopbackRangeFetcher(srv)
			eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			t.Cleanup(func() {
				close(blockCh)
				_ = eng.Close()
				fetcher.Close()
				srv.Close()
			})
			return tck.GlobalDownloadLimiterEngineCase{
				Engine: eng,
				Aware:  eng,
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeDASHTask(t, "0000000000000304", mustLocalDir(t, t.TempDir()), []string{srv.URL + "/ok.mpd"}),
						defaultTestEffectiveOptions()
				},
			}
		},
	})
}
