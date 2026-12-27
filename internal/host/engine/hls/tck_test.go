package hls

import (
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestHLS_ProtocolEngineTCK(t *testing.T) {
	tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
		NewCase: func(t *testing.T) tck.ProtocolEngineCase {
			t.Helper()

			blockCh := make(chan struct{})
			segData := deterministicBytes(901, 4096)

			mux := nethttp.NewServeMux()
			mux.HandleFunc("/ok.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
			})
			mux.HandleFunc("/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
				_, _ = w.Write(segData)
			})
			mux.HandleFunc("/slow.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nslow.ts\n#EXT-X-ENDLIST\n")
			})
			mux.HandleFunc("/slow.ts", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
				select {
				case <-blockCh:
				case <-r.Context().Done():
				}
			})
			mux.HandleFunc("/missing.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
				w.WriteHeader(nethttp.StatusNotFound)
			})

			srv := httptest.NewServer(mux)
			srv.Config.SetKeepAlivesEnabled(false)
			client := srv.Client()
			if tr, ok := client.Transport.(*nethttp.Transport); ok {
				trCopy := tr.Clone()
				trCopy.DisableKeepAlives = true
				client.Transport = trCopy
			}

			fs := osfs.NewScopedFS()
			fetcher := &loopbackRangeFetcher{client: client}
			eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))

			t.Cleanup(func() {
				close(blockCh)
				_ = eng.Close()
				fetcher.Close()
				srv.Close()
			})

			return tck.ProtocolEngineCase{
				Engine: eng,
				ValidURIs: []string{
					srv.URL + "/ok.m3u8",
					"hls+" + srv.URL + "/stream",
					"https://example.com/live/master.M3U8?sig=1",
				},
				InvalidURIs: []string{
					"http://example.com/file.mp4",
					"ftp://example.com/index.m3u8",
					"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
				},
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					dir := mustLocalDir(t, t.TempDir())
					return makeHLSTask(t, "0000000000000101", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/ok.m3u8"}),
						defaultTestEffectiveOptions()
				},
				LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					dir := mustLocalDir(t, t.TempDir())
					return makeHLSTask(t, "0000000000000102", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/slow.m3u8"}),
						defaultTestEffectiveOptions()
				},
				FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					dir := mustLocalDir(t, t.TempDir())
					return makeHLSTask(t, "0000000000000103", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/missing.m3u8"}),
						defaultTestEffectiveOptions()
				},
			}
		},
	})
}
