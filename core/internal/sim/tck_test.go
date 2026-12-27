package sim_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
)

func simTCKBaseTime() time.Time {
	return time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
}

func TestSim_TCK_ScopedRootFS_POSIX(t *testing.T) {
	tck.RunScopedRootFSSuite(t, newSimScopedFSFactory(pathalg.LocalPathFlavorPOSIX))
}

func TestSim_TCK_ScopedRootFS_Windows(t *testing.T) {
	tck.RunScopedRootFSSuite(t, newSimScopedFSFactory(pathalg.LocalPathFlavorWindows))
}

func TestSim_TCK_PermissionTightener_POSIX(t *testing.T) {
	tck.RunPermissionTightenerSuite(t, newSimPermissionTightenerFactory(pathalg.LocalPathFlavorPOSIX))
}

func TestSim_TCK_PermissionTightener_Windows(t *testing.T) {
	tck.RunPermissionTightenerSuite(t, newSimPermissionTightenerFactory(pathalg.LocalPathFlavorWindows))
}

func newSimPermissionTightenerFactory(flavor pathalg.LocalPathFlavor) tck.PermissionTightenerFactory {
	rootRaw, parentRaw, outsideTarget := "/sim-perm/state", "/sim-perm", "/sim-perm/outside/secret.txt"
	if flavor == pathalg.LocalPathFlavorWindows {
		rootRaw, parentRaw, outsideTarget = `C:\SimPerm\State`, `C:\SimPerm`, `C:\SimPerm\Outside\secret.txt`
	}
	return tck.PermissionTightenerFactory{
		New: func(t *testing.T) tck.PermissionTightenerFixture {
			sfs := sim.NewSimScopedFS(flavor)
			root := mustDir(t, rootRaw, flavor)
			return tck.PermissionTightenerFixture{
				FS:         sfs,
				Tightener:  sfs,
				Root:       root,
				CheckModes: true,
				CreateSymlinks: func(t *testing.T, rootDir pathalg.LocalDir) (tck.PermissionTightenerSymlinks, bool, error) {
					fileLink := mustDest(t, "link.db", flavor)
					if err := sfs.InjectSymlink(rootDir, fileLink, outsideTarget); err != nil {
						return tck.PermissionTightenerSymlinks{}, false, err
					}
					parentDir := mustDir(t, parentRaw, flavor)
					if err := sfs.EnsureRoot(parentDir, 0o755); err != nil {
						return tck.PermissionTightenerSymlinks{}, false, err
					}
					dirLinkDest := mustDest(t, "dir-link", flavor)
					if err := sfs.InjectSymlink(parentDir, dirLinkDest, rootRaw); err != nil {
						return tck.PermissionTightenerSymlinks{}, false, err
					}
					dirLinkRaw := parentRaw + "/dir-link"
					if flavor == pathalg.LocalPathFlavorWindows {
						dirLinkRaw = parentRaw + `\dir-link`
					}
					return tck.PermissionTightenerSymlinks{
						FileLink: fileLink,
						DirLink:  mustDir(t, dirLinkRaw, flavor),
					}, true, nil
				},
			}
		},
	}
}

func newSimScopedFSFactory(flavor pathalg.LocalPathFlavor) tck.ScopedRootFSFactory {
	rootARaw, rootBRaw, crossRaw, outsideRaw := "/sim-tck/root-a", "/sim-tck/root-b", "/sim-tck/cross-vol", "/sim-tck/outside"
	outsideTarget, dirTarget := "/sim-tck/outside/secret.txt", "/sim-tck/outside"
	if flavor == pathalg.LocalPathFlavorWindows {
		rootARaw, rootBRaw, crossRaw, outsideRaw = `C:\SimTCK\RootA`, `C:\SimTCK\RootB`, `D:\SimTCK\CrossVol`, `C:\SimTCK\Outside`
		outsideTarget, dirTarget = `C:\SimTCK\Outside\secret.txt`, `C:\SimTCK\Outside`
	}

	return tck.ScopedRootFSFactory{
		New: func(t *testing.T) tck.ScopedRootFSFixture {
			sfs := sim.NewSimScopedFS(flavor)
			rootA := mustDir(t, rootARaw, flavor)
			rootB := mustDir(t, rootBRaw, flavor)
			sfs.SetVolume(rootA, "vol-main")
			sfs.SetVolume(rootB, "vol-main")
			return tck.ScopedRootFSFixture{
				FS:    sfs,
				RootA: rootA,
				RootB: rootB,
			}
		},
		NewExpiredHandle: func(_ *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir) ports.RootHandle {
			return fs.(*sim.SimScopedFS).ExpiredRootHandle(dir)
		},
		CreateEscapeSymlink: func(t *testing.T, fx tck.ScopedRootFSFixture, root pathalg.LocalDir) (tck.EscapeSymlinkFixture, bool, error) {
			sfs := fx.FS.(*sim.SimScopedFS)
			outsideDir := mustDir(t, outsideRaw, flavor)
			if err := sfs.EnsureRoot(outsideDir, 0o755); err != nil {
				return tck.EscapeSymlinkFixture{}, false, err
			}
			outsideContent := []byte("outside-root-secret-payload-999")
			secretDest := mustDest(t, "secret.txt", flavor)
			if err := sfs.WithRoot(outsideDir, func(h ports.RootHandle) error {
				return h.AtomicReplace(secretDest, outsideContent, 0o644)
			}); err != nil {
				return tck.EscapeSymlinkFixture{}, false, err
			}
			fileLink := mustDest(t, "escape-file-link", flavor)
			dirLink := mustDest(t, "escape-dir-link", flavor)
			if err := sfs.InjectSymlink(root, fileLink, outsideTarget); err != nil {
				return tck.EscapeSymlinkFixture{}, false, err
			}
			if err := sfs.InjectSymlink(root, dirLink, dirTarget); err != nil {
				return tck.EscapeSymlinkFixture{}, false, err
			}
			plantedDest := mustDest(t, "tck-planted.txt", flavor)
			subDest := mustDest(t, "tck-sub", flavor)
			return tck.EscapeSymlinkFixture{
				FileLink:       fileLink,
				DirLink:        dirLink,
				OutsideName:    "secret.txt",
				OutsideContent: outsideContent,
				OutsideFingerprint: func(t *testing.T) string {
					data, err := sfs.ReadFileVolatile(outsideDir, secretDest)
					if err != nil {
						t.Fatalf("outside secret missing: %v", err)
					}
					sum := sha256.Sum256(data)
					return fmt.Sprintf("%s:%v:%v",
						hex.EncodeToString(sum[:]),
						sfs.FileExists(outsideDir, plantedDest),
						sfs.FileExists(outsideDir, subDest),
					)
				},
			}, true, nil
		},
		CrossVolumeRoot: func(t *testing.T, fx tck.ScopedRootFSFixture) (pathalg.LocalDir, bool, error) {
			sfs := fx.FS.(*sim.SimScopedFS)
			crossDir := mustDir(t, crossRaw, flavor)
			sfs.SetVolume(crossDir, "vol-cross")
			return crossDir, true, nil
		},
	}
}

func TestSim_TCK_TaskRepo(t *testing.T) {
	tck.RunTaskRepoSuite(t, func(*testing.T) ports.TaskRepo {
		return sim.NewSimTaskRepo()
	})
}

func TestSim_TCK_ClockAndLimiter_Synctest(t *testing.T) {
	tck.RunClockAndLimiterSuite(t, tck.ClockFactory{
		NewClock: func(*testing.T) (ports.Clock, func(time.Duration)) {
			return sim.NewSynctestClock(simTCKBaseTime()), nil
		},
		Bubble: synctest.Test,
	})
}

func TestSim_TCK_ClockAndLimiter_Manual(t *testing.T) {
	tck.RunClockAndLimiterSuite(t, tck.ClockFactory{
		NewClock: func(*testing.T) (ports.Clock, func(time.Duration)) {
			clk := sim.NewManualClock(simTCKBaseTime())
			return clk, clk.Advance
		},
	})
}

func TestSim_TCK_RangeFetcherAndSink(t *testing.T) {
	fetchFactory := tck.RangeFetcherFactory{
		Bubble: synctest.Test,
		NewCase: func(*testing.T) tck.RangeFetcherCase {
			clk := sim.NewSynctestClock(simTCKBaseTime())
			fetcher := sim.NewSimRangeFetcher(clk, sim.NewSeededRand(2026))
			payload := tck.DeterministicPayload(42, 65536)

			const (
				validURI      = "https://sim.test/payload.bin"
				redirectURI   = "https://sim.test/redirect.bin"
				redirectLoopA = "https://sim.test/loop-a.bin"
				redirectLoopB = "https://sim.test/loop-b.bin"
				unknownLenURI = "https://sim.test/stream.bin"
				noRangeURI    = "https://sim.test/norange.bin"
				slowURI       = "https://sim.test/slow.bin"
				notFoundURI   = "https://sim.test/404.bin"
				expiredURI    = "https://sim.test/403.bin"
				transientURI  = "https://sim.test/429.bin"
			)
			fetcher.RegisterResource(sim.SimResource{
				URIs:              []string{validURI},
				TotalLength:       int64(len(payload)),
				Body:              payload,
				AcceptRanges:      true,
				ETag:              `"sim-etag-1"`,
				LastModified:      "Mon, 01 Jun 2026 12:00:00 GMT",
				SuggestedFileName: "中文-report.bin",
				ContentType:       "application/octet-stream",
			})
			fetcher.RegisterRedirect(redirectURI, validURI)
			fetcher.RegisterRedirect(redirectLoopA, redirectLoopB)
			fetcher.RegisterRedirect(redirectLoopB, redirectLoopA)
			fetcher.RegisterResource(sim.SimResource{
				URIs:               []string{unknownLenURI},
				TotalLength:        task.UnknownLength,
				UnknownLengthBytes: 2048,
				ContentSeed:        91,
				AcceptRanges:       false,
			})
			fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{noRangeURI},
				TotalLength:  int64(len(payload)),
				Body:         payload,
				AcceptRanges: false,
			})
			fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{slowURI},
				TotalLength:  int64(len(payload)),
				Body:         payload,
				AcceptRanges: true,
			})
			fetcher.SetFaultPolicy(expiredURI, sim.SimFetchFaultPolicy{HTTPStatus: 403})
			fetcher.SetFaultPolicy(transientURI, sim.SimFetchFaultPolicy{HTTPStatus: 429, RetryAfter: time.Second})
			fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
				if call.URI == slowURI && call.Op == sim.FetchOpRange {
					return sim.SimFetchFault{HasStallAfter: true, StallAfterBytes: 0, StallForever: true}
				}
				switch call.URI {
				case expiredURI:
					return sim.SimFetchFault{HTTPStatus: 403}
				case transientURI:
					return sim.SimFetchFault{HTTPStatus: 429, RetryAfter: time.Second}
				default:
					return sim.SimFetchFault{}
				}
			})

			return tck.RangeFetcherCase{
				Fetcher:             fetcher,
				Payload:             payload,
				ValidURI:            validURI,
				ETag:                `"sim-etag-1"`,
				LastModified:        "Mon, 01 Jun 2026 12:00:00 GMT",
				SuggestedFileName:   "中文-report.bin",
				NotFoundURI:         notFoundURI,
				ExpiredURI:          expiredURI,
				TransientURI:        transientURI,
				NoRangeURI:          noRangeURI,
				SlowURI:             slowURI,
				RedirectURI:         redirectURI,
				TooManyRedirectsURI: redirectLoopA,
				UnknownLengthURI:    unknownLenURI,
			}
		},
	}

	sinkFactory := tck.DiskSinkFactoryFixture{
		Bubble: synctest.Test,
		NewCase: func(t *testing.T) tck.DiskSinkCase {
			clk := sim.NewSynctestClock(simTCKBaseTime())
			sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
			dir := mustDir(t, "/sim-tck/sink", pathalg.LocalPathFlavorPOSIX)
			factory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
				Budget:          sim.NewSimBufferBudget(1 << 20),
				Clock:           clk,
				Rand:            sim.NewSeededRand(7),
				WriteLatency:    time.Millisecond,
				OutOfOrderFlush: true,
			})
			return tck.DiskSinkCase{
				Factory: factory,
				FS:      sfs,
				Dir:     dir,
			}
		},
	}

	tck.RunRangeFetcherAndSinkSuite(t, fetchFactory, sinkFactory)
	t.Run("ReadableDiskSink", func(t *testing.T) {
		tck.RunReadableDiskSinkSuite(t, sinkFactory)
	})
}

func TestSim_TCK_HookDispatcher(t *testing.T) {
	tck.RunHookDispatcherSuite(t, tck.HookDispatcherFactory{
		Bubble: synctest.Test,
		NewCase: func(t *testing.T) tck.HookDispatcherCase {
			clk := sim.NewSynctestClock(simTCKBaseTime())
			disp, err := sim.NewSimHookDispatcher(clk)
			if err != nil {
				t.Fatalf("NewSimHookDispatcher: %v", err)
			}
			return tck.HookDispatcherCase{
				Dispatcher:      disp,
				DeliveredEvents: disp.DeliveredEvents,
				SlowDispatcher: func(t *testing.T) ports.HookDispatcher {
					slow, sErr := sim.NewSimHookDispatcher(clk)
					if sErr != nil {
						t.Fatalf("NewSimHookDispatcher(slow): %v", sErr)
					}
					slow.SetDeliveryLatency(time.Second)
					return slow
				},
				Flavor: pathalg.LocalPathFlavorPOSIX,
			}
		},
	})
}

func TestSim_TCK_ProtocolEngine(t *testing.T) {
	const (
		completeURI = "https://sim.test/complete.bin"
		longURI     = "https://sim.test/long.bin"
		errorURI    = "https://sim.test/error.bin"
	)

	makeCaseTask := func(t *testing.T, id task.TaskID, uri string) (*task.Task, option.EffectiveTaskOptions) {
		t.Helper()
		tk := makeSimTask(t, id, task.StateResolving, int64(id), simTCKBaseTime())
		tk.URIs = []string{uri}
		opts, err := option.ResolveEffectiveOptions(
			option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{},
		)
		if err != nil {
			t.Fatalf("ResolveEffectiveOptions: %v", err)
		}
		return tk, opts
	}

	tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
		Bubble: synctest.Test,
		NewCase: func(*testing.T) tck.ProtocolEngineCase {
			clk := sim.NewSynctestClock(simTCKBaseTime())
			eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
				Protocol: task.ProtocolHTTP,
				Clock:    clk,
				BehaviorHook: func(tk *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
					if len(tk.URIs) > 0 {
						switch tk.URIs[0] {
						case longURI:
							return sim.SimSessionBehavior{
								ResolveDelay:     2 * time.Millisecond,
								StepDelay:        5 * time.Millisecond,
								Steps:            2,
								TotalLength:      8192,
								AcceptRanges:     true,
								HoldUntilStopped: true,
							}
						case errorURI:
							return sim.SimSessionBehavior{
								ResolveDelay:      2 * time.Millisecond,
								StepDelay:         2 * time.Millisecond,
								Steps:             3,
								TotalLength:       4096,
								TransferError:     ports.ErrFatalRemote,
								TransferErrorCode: 3,
								ErrorAtStep:       1,
							}
						}
					}
					return sim.SimSessionBehavior{
						ResolveDelay: 2 * time.Millisecond,
						StepDelay:    2 * time.Millisecond,
						Steps:        4,
						TotalLength:  4096,
						AcceptRanges: true,
					}
				},
			})
			return tck.ProtocolEngineCase{
				Engine:      eng,
				ValidURIs:   []string{"http://sim.test/a.bin", "https://sim.test/b.bin"},
				InvalidURIs: []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", "ftp://sim.test/c.bin"},
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeCaseTask(t, 1001, completeURI)
				},
				LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeCaseTask(t, 1002, longURI)
				},
				FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeCaseTask(t, 1003, errorURI)
				},
			}
		},
	})
}
