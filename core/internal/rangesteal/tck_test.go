package rangesteal_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports/tck"
)

func testBaseTime() time.Time {
	return time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
}

func TestRangeSteal_TCK_ProtocolEngine(t *testing.T) {
	const (
		completeURI = "https://cdn.example.test/complete.bin"
		longURI     = "https://cdn.example.test/long.bin"
		errorURI    = "https://cdn.example.test/missing-404.bin"
	)

	tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
		Bubble: synctest.Test,
		NewCase: func(t *testing.T) tck.ProtocolEngineCase {
			clk := sim.NewSynctestClock(testBaseTime())
			rng := sim.NewSeededRand(20260601)
			sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
			dir := mustDir(t, "/downloads/tck", pathalg.LocalPathFlavorPOSIX)

			fetcher := sim.NewSimRangeFetcher(clk, rng)
			completePayload := tck.DeterministicPayload(11, 256<<10)
			longPayload := tck.DeterministicPayload(22, 4<<20)

			fetcher.RegisterResource(sim.SimResource{
				URIs:              []string{completeURI},
				TotalLength:       int64(len(completePayload)),
				Body:              completePayload,
				AcceptRanges:      true,
				ETag:              `"tck-complete-v1"`,
				LastModified:      "Mon, 01 Jun 2026 12:00:00 GMT",
				SuggestedFileName: "complete.bin",
			})
			fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{longURI},
				TotalLength:  int64(len(longPayload)),
				Body:         longPayload,
				AcceptRanges: true,
				ETag:         `"tck-long-v1"`,
			})
			fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
				if call.URI == longURI && call.Op == sim.FetchOpRange {
					return sim.SimFetchFault{
						BytesPerSecond: 64 << 10,
						ReadChunkSize:  8 << 10,
					}
				}
				return sim.SimFetchFault{}
			})

			sinkFactory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
				Budget:          sim.NewSimBufferBudget(1 << 20),
				Clock:           clk,
				Rand:            sim.NewSeededRand(77),
				WriteLatency:    time.Millisecond,
				OutOfOrderFlush: true,
			})

			eng, err := rangesteal.New(rangesteal.Config{
				Fetcher:          fetcher,
				SinkFactory:      sinkFactory,
				FS:               sfs,
				Clock:            clk,
				ProgressInterval: 50 * time.Millisecond,
				WatchdogInterval: 100 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("rangesteal.New: %v", err)
			}

			makeTask := func(t *testing.T, id int64, uri string) (*task.Task, option.EffectiveTaskOptions) {
				t.Helper()
				tk := makeHTTPTask(t, id, dir, []string{uri})
				opts := defaultEffectiveOptions(t)
				opts.Split = 4
				opts.MaxConnectionPerServer = 4
				opts.MinSplitSize = mustByteSize(t, 64<<10)
				return tk, opts
			}

			return tck.ProtocolEngineCase{
				Engine: eng,
				ValidURIs: []string{
					"http://example.com/file.iso",
					"https://cdn.example.com:8443/path/to/archive.tar.gz?sig=abc",
					"HTTP://[::1]:8080/v6.bin",
				},
				InvalidURIs: []string{
					"ftp://example.com/file.iso",
					"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
					"http://",
					"https:///no-host.bin",
					"http://:8080/no-host.bin",
				},
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeTask(t, 1001, completeURI)
				},
				LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeTask(t, 1002, longURI)
				},
				FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeTask(t, 1003, errorURI)
				},
			}
		},
	})
}
