package transmission

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

type fakeSessionBackend struct {
	mu            sync.Mutex
	tasks         []*task.Task
	searchErr     error
	optsSnap      engine.GlobalOptionsSnapshot
	getOptsErr    error
	changeOptsErr error
	changedLayers []option.GlobalOptionLayer
}

func (f *fakeSessionBackend) IsValid() bool { return true }

func (f *fakeSessionBackend) Search(_ context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.searchErr != nil {
		return engine.SearchResult{}, f.searchErr
	}
	items := make([]*task.Task, 0, len(f.tasks))
	for _, t := range f.tasks {
		if len(filter.Protocols) > 0 && t != nil {
			matched := false
			for _, p := range filter.Protocols {
				if t.Protocol == p {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		items = append(items, t)
	}
	return engine.SearchResult{Items: items, Total: len(items)}, nil
}

func (f *fakeSessionBackend) GetEffectiveGlobalOptions(_ context.Context) (engine.GlobalOptionsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getOptsErr != nil {
		return engine.GlobalOptionsSnapshot{}, f.getOptsErr
	}
	return f.optsSnap.Clone(), nil
}

func (f *fakeSessionBackend) ChangeGlobalOption(_ context.Context, layer option.GlobalOptionLayer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changeOptsErr != nil {
		return f.changeOptsErr
	}
	f.changedLayers = append(f.changedLayers, layer.Clone())
	return nil
}

func (f *fakeSessionBackend) GetTaskOption(context.Context, task.GID) (option.EffectiveTaskOptions, error) {
	return option.EffectiveTaskOptions{}, nil
}

func (f *fakeSessionBackend) Trackers(context.Context, task.GID) ([]engine.TrackerInfo, error) {
	return nil, nil
}

func (f *fakeSessionBackend) Peers(context.Context, task.GID) ([]engine.PeerInfo, error) {
	return nil, nil
}

func (f *fakeSessionBackend) AddTorrent(context.Context, engine.AddTorrentRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSessionBackend) AddURI(context.Context, engine.AddURIRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSessionBackend) SetFilePriorities(context.Context, task.GID, map[int]int) error {
	return nil
}

func (f *fakeSessionBackend) Pause(context.Context, task.GID) error      { return nil }
func (f *fakeSessionBackend) Unpause(context.Context, task.GID) error    { return nil }
func (f *fakeSessionBackend) Recheck(context.Context, task.GID) error    { return nil }
func (f *fakeSessionBackend) Reannounce(context.Context, task.GID) error { return nil }

func (f *fakeSessionBackend) RemoveWithOptions(context.Context, task.GID, engine.RemoveOptions) (engine.RemoveResult, error) {
	return engine.RemoveResult{}, nil
}

func (f *fakeSessionBackend) ChangePosition(context.Context, task.GID, int, engine.PositionHow) (int, error) {
	return 0, nil
}

func (f *fakeSessionBackend) ChangeTaskOption(context.Context, task.GID, option.TaskOptionLayer) error {
	return nil
}

func (f *fakeSessionBackend) SetTags(context.Context, task.GID, []task.TagName) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSessionBackend) MoveLocation(context.Context, task.GID, engine.MoveLocationRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSessionBackend) RenamePath(context.Context, task.GID, engine.RenamePathRequest) (*task.Task, error) {
	return nil, nil
}

func mustBTTask(t *testing.T, id int64, infoHashHex string, state task.TaskStateKind) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(task.TaskID(id))
	if err != nil {
		t.Fatalf("GIDFromTaskID(%d): %v", id, err)
	}
	tk := &task.Task{
		ID:       task.TaskID(id),
		GID:      gid,
		Protocol: task.ProtocolBitTorrent,
		State:    state,
	}
	if infoHashHex != "" {
		ih, err := task.ParseInfoHash(infoHashHex)
		if err != nil {
			t.Fatalf("ParseInfoHash(%q): %v", infoHashHex, err)
		}
		tk.InfoHash = algebraic.Some(ih)
	}
	return tk
}

func mustCallSessionRPC(t *testing.T, h *Handler, payload string) (int, map[string]any) {
	t.Helper()
	sid := doRPC(h, http.MethodPost, rpcPath, `{}`, "", "", "", "").Header().Get(SessionIDHeader)
	rec := doRPC(h, http.MethodPost, rpcPath, payload, "", "", sid, "")
	var out map[string]any
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response %q: %v", rec.Body.String(), err)
	}
	return rec.Code, out
}

func TestIDMap_BatchSortingPruningAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroGID task.GID
	var nilMap *IDMap
	if nilMap.Assign(zeroGID) != 0 {
		t.Fatalf("nil Assign != 0")
	}
	if id, ok := nilMap.ID(zeroGID); ok || id != 0 {
		t.Fatalf("nil ID = (%d, %v)", id, ok)
	}
	if got := nilMap.Sync(nil); len(got) != 0 {
		t.Fatalf("nil Sync = %v", got)
	}
	if _, err := nilMap.ResolveIDs(nil, nil); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil ResolveIDs err = %v, want ErrHandlerInvalid", err)
	}

	m := NewIDMap()
	if m.Assign(zeroGID) != 0 {
		t.Fatalf("Assign(invalid GID) != 0")
	}
	// Use 64-bit Snowflake-scale IDs > 2^53 to verify compact int32 mapping.
	t3 := mustBTTask(t, (1<<55)+30, strings.Repeat("c", 40), task.StateActive)
	t1 := mustBTTask(t, (1<<55)+10, strings.Repeat("a", 40), task.StateActive)
	t2 := mustBTTask(t, (1<<55)+20, strings.Repeat("b", 40), task.StatePaused)
	tHTTP := mustBTTask(t, (1<<55)+5, "", task.StateActive)
	tHTTP.Protocol = task.ProtocolHTTP
	tRemoved := mustBTTask(t, (1<<55)+1, strings.Repeat("d", 40), task.StateRemoved)

	ids := m.Sync([]*task.Task{nil, t3, tHTTP, t1, tRemoved, t2})
	if ids[t1.GID] != 1 || ids[t2.GID] != 2 || ids[t3.GID] != 3 || len(ids) != 3 {
		t.Fatalf("Sync sorted allocation = %v, want t1=1 t2=2 t3=3", ids)
	}
	if _, ok := m.ID(tHTTP.GID); ok {
		t.Fatalf("HTTP task must not be allocated")
	}
	if _, ok := m.ID(tRemoved.GID); ok {
		t.Fatalf("removed task must not be allocated")
	}

	// Prune t2 and add t4 -> t2 removed, t1/t3 stable, t4 gets 4 (no ABA reuse of 2).
	t4 := mustBTTask(t, (1<<55)+40, strings.Repeat("e", 40), task.StateSeeding)
	ids2 := m.Sync([]*task.Task{t4, t3, t1})
	if ids2[t1.GID] != 1 || ids2[t3.GID] != 3 || ids2[t4.GID] != 4 {
		t.Fatalf("Sync after prune = %v, want t1=1 t3=3 t4=4", ids2)
	}
	if _, ok := m.ID(t2.GID); ok {
		t.Fatalf("pruned GID still present in IDMap")
	}
	// Pruned ID 2 must not match anything.
	got, err := m.ResolveIDs([]*task.Task{t1, t3, t4}, jsontext.Value("2"))
	if err != nil || len(got) != 0 {
		t.Fatalf("ResolveIDs(pruned id 2) = (%d, %v), want (0, nil)", len(got), err)
	}
	if id := m.Assign(t4.GID); id != 4 {
		t.Fatalf("Assign(existing) = %d, want 4", id)
	}
}

func TestIDMap_ResolveIDsSelectorsAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	m := NewIDMap()
	h1 := "0123456789abcdef0123456789abcdef01234567"
	t1 := mustBTTask(t, 100, h1, task.StateActive)
	t2 := mustBTTask(t, 200, "", task.StatePaused) // falls back to GID hash
	tRem := mustBTTask(t, 300, strings.Repeat("f", 40), task.StateRemoved)
	all := []*task.Task{t1, t2, tRem}

	// Omitted, null, and "recently-active" all return active/non-removed BT tasks.
	for _, raw := range []jsontext.Value{nil, jsontext.Value("null"), jsontext.Value(`"recently-active"`)} {
		got, err := m.ResolveIDs(all, raw)
		if err != nil || len(got) != 2 {
			t.Fatalf("ResolveIDs(%s) = (%d, %v), want 2", string(raw), len(got), err)
		}
	}

	// Single int32, unknown int32, single case-insensitive hashString, GID fallback, empty array.
	got, err := m.ResolveIDs(all, jsontext.Value("1"))
	if err != nil || len(got) != 1 || got[0].GID != t1.GID {
		t.Fatalf("ResolveIDs(1) = (%v, %v)", got, err)
	}
	got, err = m.ResolveIDs(all, jsontext.Value("999"))
	if err != nil || len(got) != 0 {
		t.Fatalf("ResolveIDs(999) = (%v, %v), want empty", got, err)
	}
	got, err = m.ResolveIDs(all, jsontext.Value(`"`+strings.ToUpper(h1)+`"`))
	if err != nil || len(got) != 1 || got[0].GID != t1.GID {
		t.Fatalf("ResolveIDs(upper hash) = (%v, %v)", got, err)
	}
	got, err = m.ResolveIDs(all, jsontext.Value(`"`+strings.ToUpper(t2.GID.String())+`"`))
	if err != nil || len(got) != 1 || got[0].GID != t2.GID {
		t.Fatalf("ResolveIDs(GID fallback) = (%v, %v)", got, err)
	}
	got, err = m.ResolveIDs(all, jsontext.Value("[]"))
	if err != nil || len(got) != 0 {
		t.Fatalf("ResolveIDs([]) = (%v, %v), want empty", got, err)
	}

	// Mixed array with duplicates & unknown entries preserves order and deduplicates.
	mixed := jsontext.Value(fmt.Sprintf(`[2, %q, 2, %q, 999, "deadbeef"]`, strings.ToUpper(h1), h1))
	got, err = m.ResolveIDs(all, mixed)
	if err != nil || len(got) != 2 || got[0].GID != t2.GID || got[1].GID != t1.GID {
		t.Fatalf("ResolveIDs(mixed) = (%v, %v), want [t2, t1]", got, err)
	}

	// Invalid selectors fail closed with ErrBadRequest.
	for _, bad := range []string{
		`0`, `-1`, `1.5`, `2147483648`, `""`, `"   "`, `true`, `{}`,
		`[0]`, `[-5]`, `[1.5]`, `[""]`, `[null]`, `[true]`, `[{}]`,
	} {
		if _, err := m.ResolveIDs(all, jsontext.Value(bad)); !errors.Is(err, ErrBadRequest) {
			t.Errorf("ResolveIDs(%s) err = %v, want ErrBadRequest", bad, err)
		}
	}
}

func TestIDMap_ConcurrentRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	m := NewIDMap()
	tasks := []*task.Task{
		mustBTTask(t, 10, strings.Repeat("1", 40), task.StateActive),
		mustBTTask(t, 20, strings.Repeat("2", 40), task.StatePaused),
		mustBTTask(t, 30, strings.Repeat("3", 40), task.StateSeeding),
	}
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for w := range 4 {
			idx := w
			if err := n.Go(func(_ context.Context) error {
				for range 40 {
					m.Sync(tasks[:2+(idx%2)])
					m.Assign(tasks[idx%len(tasks)].GID)
					_, _ = m.ID(tasks[0].GID)
					if _, err := m.ResolveIDs(tasks, jsontext.Value(`[1, "`+strings.Repeat("2", 40)+`"]`)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("IDMap concurrent race: %v", err)
	}
}

func TestSessionGet_FullFieldsUnitsAndProjection(t *testing.T) {
	defer goleak.VerifyNone(t)

	dlLimit, _ := option.NewByteRate(1_500_000) // 1500 kB/s
	ulLimit, _ := option.NewByteRate(500)       // sub-1kB/s positive -> clamps to 1 kB/s
	fb := &fakeSessionBackend{
		optsSnap: engine.GlobalOptionsSnapshot{
			Global: option.EffectiveGlobalOptions{
				MaxOverallDownloadLimit: dlLimit,
				MaxOverallUploadLimit:   ulLimit,
				MaxConcurrentDownloads:  8,
			},
			Defaults: option.EffectiveTaskOptions{
				Dir:       algebraic.Some("/downloads"),
				TempDir:   algebraic.Some("/incomplete"),
				SeedRatio: 2.0,
				SeedTime:  algebraic.Some(algebraic.FromStdDuration(90 * time.Minute)),
			},
		},
	}
	h, err := newHandlerWithBackend(Config{
		BTRuntimeInfoFunc: func() compat.BTRuntimeInfo {
			return compat.BTRuntimeInfo{ListenPort: 51413, EnableDHT: true, EnablePEX: true, EnableLPD: false}
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	code, out := mustCallSessionRPC(t, h, `{"method":"session-get","tag":101}`)
	if code != http.StatusOK || out["result"] != "success" || out["tag"] != float64(101) {
		t.Fatalf("session-get status/envelope = (%d, %v)", code, out)
	}
	args := out["arguments"].(map[string]any)
	checks := map[string]any{
		"rpc-version":                float64(17),
		"rpc-version-minimum":        float64(14),
		"version":                    DefaultBuildVersion,
		"download-dir":               "/downloads",
		"incomplete-dir":             "/incomplete",
		"incomplete-dir-enabled":     true,
		"speed-limit-down":           float64(1500),
		"speed-limit-down-enabled":   true,
		"speed-limit-up":             float64(1),
		"speed-limit-up-enabled":     true,
		"seedRatioLimit":             float64(2.0),
		"seedRatioLimited":           true,
		"idle-seeding-limit":         float64(90),
		"idle-seeding-limit-enabled": true,
		"download-queue-size":        float64(8),
		"download-queue-enabled":     true,
		"dht-enabled":                true,
		"pex-enabled":                true,
		"lpd-enabled":                false,
		"peer-port":                  float64(51413),
	}
	for k, want := range checks {
		if args[k] != want {
			t.Errorf("session-get[%q] = %#v, want %#v", k, args[k], want)
		}
	}
	units := args["units"].(map[string]any)
	if units["speed-bytes"] != float64(1000) || units["size-bytes"] != float64(1000) || units["memory-bytes"] != float64(1024) {
		t.Fatalf("units = %v", units)
	}

	// Field projection returns only requested keys.
	_, proj := mustCallSessionRPC(t, h, `{"method":"session-get","arguments":{"fields":["rpc-version","version"]}}`)
	projArgs := proj["arguments"].(map[string]any)
	if len(projArgs) != 2 || projArgs["rpc-version"] != float64(17) || projArgs["version"] != DefaultBuildVersion {
		t.Fatalf("projected session-get = %v", projArgs)
	}

	// Unlimited/unset options + explicit SeedTime=Some(0) + sub-minute SeedTime + backend error mapping.
	fb.optsSnap = engine.GlobalOptionsSnapshot{}
	_, unlim := mustCallSessionRPC(t, h, `{"method":"session-get"}`)
	uArgs := unlim["arguments"].(map[string]any)
	if uArgs["speed-limit-down-enabled"] != false || uArgs["speed-limit-down"] != float64(0) ||
		uArgs["seedRatioLimited"] != false || uArgs["idle-seeding-limit-enabled"] != false ||
		uArgs["idle-seeding-limit"] != float64(0) || uArgs["incomplete-dir-enabled"] != false {
		t.Fatalf("unlimited session-get = %v", uArgs)
	}
	fb.optsSnap.Defaults.SeedTime = algebraic.Some(algebraic.ZeroDuration())
	_, zeroST := mustCallSessionRPC(t, h, `{"method":"session-get"}`)
	zArgs := zeroST["arguments"].(map[string]any)
	if zArgs["idle-seeding-limit-enabled"] != true || zArgs["idle-seeding-limit"] != float64(0) {
		t.Fatalf("SeedTime=Some(0) session-get = (en:%v, min:%v), want (true, 0)", zArgs["idle-seeding-limit-enabled"], zArgs["idle-seeding-limit"])
	}
	fb.optsSnap.Defaults.SeedTime = algebraic.Some(algebraic.FromStdDuration(30 * time.Second))
	_, subMin := mustCallSessionRPC(t, h, `{"method":"session-get"}`)
	smArgs := subMin["arguments"].(map[string]any)
	if smArgs["idle-seeding-limit-enabled"] != true || smArgs["idle-seeding-limit"] != float64(1) {
		t.Fatalf("SeedTime=Some(30s) session-get = (en:%v, min:%v), want (true, 1)", smArgs["idle-seeding-limit-enabled"], smArgs["idle-seeding-limit"])
	}
	fb.getOptsErr = engine.ErrEngineClosed
	_, errOut := mustCallSessionRPC(t, h, `{"method":"session-get"}`)
	if !strings.HasPrefix(errOut["result"].(string), "engine closed:") {
		t.Fatalf("session-get error result = %v", errOut["result"])
	}
}

func TestSessionSet_KBpsConversionAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := &fakeSessionBackend{}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Set all global options with kB/s (1000 bytes/s) conversion.
	_, out := mustCallSessionRPC(t, h, `{"method":"session-set","arguments":{
		"download-dir":"/media/dl",
		"incomplete-dir":"/media/tmp",
		"incomplete-dir-enabled":true,
		"speed-limit-down":2500,
		"speed-limit-down-enabled":true,
		"speed-limit-up":500,
		"speed-limit-up-enabled":true,
		"seedRatioLimit":1.5,
		"seedRatioLimited":true,
		"idle-seeding-limit":45,
		"idle-seeding-limit-enabled":true,
		"download-queue-size":10
	}}`)
	if out["result"] != "success" {
		t.Fatalf("session-set result = %v", out)
	}
	if len(fb.changedLayers) != 1 {
		t.Fatalf("changedLayers len = %d, want 1", len(fb.changedLayers))
	}
	got := fb.changedLayers[0]
	if d, _ := got.Dir.Get(); d != "/media/dl" {
		t.Errorf("Dir = %q", d)
	}
	if td, _ := got.TempDir.Get(); td != "/media/tmp" {
		t.Errorf("TempDir = %q", td)
	}
	if dl, _ := got.MaxOverallDownloadLimit.Get(); dl.BytesPerSec() != 2_500_000 {
		t.Errorf("MaxOverallDownloadLimit = %d, want 2500000", dl.BytesPerSec())
	}
	if ul, _ := got.MaxOverallUploadLimit.Get(); ul.BytesPerSec() != 500_000 {
		t.Errorf("MaxOverallUploadLimit = %d, want 500000", ul.BytesPerSec())
	}
	if sr, _ := got.SeedRatio.Get(); sr != 1.5 {
		t.Errorf("SeedRatio = %v, want 1.5", sr)
	}
	if st, _ := got.SeedTime.Get(); st.Std() != 45*time.Minute {
		t.Errorf("SeedTime = %v, want 45m", st.Std())
	}
	if q, _ := got.MaxConcurrentDownloads.Get(); q != 10 {
		t.Errorf("MaxConcurrentDownloads = %d, want 10", q)
	}
}

func TestSessionSet_DisableFlagsAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := &fakeSessionBackend{}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Disable flags override numeric values and map to unlimited/zero without error.
	_, out := mustCallSessionRPC(t, h, `{"method":"session-set","arguments":{
		"incomplete-dir":"",
		"incomplete-dir-enabled":false,
		"speed-limit-down":999,
		"speed-limit-down-enabled":false,
		"speed-limit-up":888,
		"speed-limit-up-enabled":false,
		"seedRatioLimit":3.0,
		"seedRatioLimited":false,
		"idle-seeding-limit":60,
		"idle-seeding-limit-enabled":false
	}}`)
	if out["result"] != "success" || len(fb.changedLayers) != 1 {
		t.Fatalf("disable session-set = (%v, layers=%d)", out, len(fb.changedLayers))
	}
	dis := fb.changedLayers[0]
	if dis.TempDir.IsSome() {
		t.Errorf("disabled incomplete-dir must not set empty TempDir")
	}
	if dl, ok := dis.MaxOverallDownloadLimit.Get(); !ok || !dl.IsUnlimited() {
		t.Errorf("disabled dl limit = (%v, %v)", dl, ok)
	}
	if ul, ok := dis.MaxOverallUploadLimit.Get(); !ok || !ul.IsUnlimited() {
		t.Errorf("disabled ul limit = (%v, %v)", ul, ok)
	}
	if sr, ok := dis.SeedRatio.Get(); !ok || sr != 0 {
		t.Errorf("disabled seedRatio = (%v, %v)", sr, ok)
	}
	if dis.SeedTime.IsSome() {
		t.Errorf("disabled idle-seeding-limit must leave SeedTime None (never write Some(0)), got %v", dis.SeedTime)
	}

	// Explicit enabled=true with 0 minutes DOES write Some(0) (--seed-time=0).
	_, out = mustCallSessionRPC(t, h, `{"method":"session-set","arguments":{"idle-seeding-limit":0,"idle-seeding-limit-enabled":true}}`)
	if out["result"] != "success" || len(fb.changedLayers) != 2 {
		t.Fatalf("explicit 0m seed-time = (%v, layers=%d)", out, len(fb.changedLayers))
	}
	if st, ok := fb.changedLayers[1].SeedTime.Get(); !ok || !st.IsZero() {
		t.Errorf("explicit 0m seedTime = (%v, %v), want (0s, true)", st, ok)
	}

	// No-op / unrecognized keys succeed without invoking ChangeGlobalOption.
	_, out = mustCallSessionRPC(t, h, `{"method":"session-set","arguments":{"alt-speed-enabled":false}}`)
	if out["result"] != "success" || len(fb.changedLayers) != 2 {
		t.Fatalf("no-op session-set = (%v, layers=%d)", out, len(fb.changedLayers))
	}

	// Invalid payloads fail cleanly without invoking ChangeGlobalOption.
	for _, bad := range []string{
		`{"method":"session-set","arguments":{"speed-limit-down":-1}}`,
		`{"method":"session-set","arguments":{"speed-limit-up":9223372036854776}}`,
		`{"method":"session-set","arguments":{"seedRatioLimit":-0.5}}`,
		`{"method":"session-set","arguments":{"idle-seeding-limit":-10}}`,
		`{"method":"session-set","arguments":{"download-dir":""}}`,
		`{"method":"session-set","arguments":{"download-queue-size":0}}`,
	} {
		_, errOut := mustCallSessionRPC(t, h, bad)
		if errOut["result"] == "success" {
			t.Errorf("invalid session-set %s unexpectedly succeeded", bad)
		}
	}
	if len(fb.changedLayers) != 2 {
		t.Fatalf("invalid session-set mutated backend: layers=%d", len(fb.changedLayers))
	}
}

func TestSessionStats_BTOnlyCountsSpeedsAndClock(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	tAct := mustBTTask(t, 1, strings.Repeat("1", 40), task.StateActive)
	tAct.Progress = task.TaskProgress{DownloadSpeed: 1000, UploadSpeed: 200, CompletedLength: 5000, UploadedLength: 1000}
	tSeed := mustBTTask(t, 2, strings.Repeat("2", 40), task.StateSeeding)
	tSeed.Progress = task.TaskProgress{UploadSpeed: 800, CompletedLength: 9000, UploadedLength: 4000}
	tPend := mustBTTask(t, 3, strings.Repeat("3", 40), task.StatePending)
	tPause := mustBTTask(t, 4, strings.Repeat("4", 40), task.StatePaused)
	tDone := mustBTTask(t, 5, strings.Repeat("5", 40), task.StateCompleted)
	tErr := mustBTTask(t, 6, strings.Repeat("6", 40), task.StateError)
	tRem := mustBTTask(t, 7, strings.Repeat("7", 40), task.StateRemoved)
	tHTTP := mustBTTask(t, 8, "", task.StateActive)
	tHTTP.Protocol = task.ProtocolHTTP
	tHTTP.Progress = task.TaskProgress{DownloadSpeed: 999999, CompletedLength: 888888}

	fb := &fakeSessionBackend{tasks: []*task.Task{tAct, tSeed, tPend, tPause, tDone, tErr, tRem, tHTTP}}
	h, err := newHandlerWithBackend(Config{Clock: clock}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	mu.Lock()
	now = now.Add(125 * time.Second)
	mu.Unlock()

	_, out := mustCallSessionRPC(t, h, `{"method":"session-stats"}`)
	if out["result"] != "success" {
		t.Fatalf("session-stats result = %v", out)
	}
	args := out["arguments"].(map[string]any)
	if args["activeTorrentCount"] != float64(3) || args["pausedTorrentCount"] != float64(3) || args["torrentCount"] != float64(6) {
		t.Fatalf("counts = active:%v paused:%v total:%v", args["activeTorrentCount"], args["pausedTorrentCount"], args["torrentCount"])
	}
	if args["downloadSpeed"] != float64(1000) || args["uploadSpeed"] != float64(1000) {
		t.Fatalf("speeds = dl:%v ul:%v, want 1000/1000 (HTTP excluded)", args["downloadSpeed"], args["uploadSpeed"])
	}
	for _, key := range []string{"current-stats", "cumulative-stats"} {
		b := args[key].(map[string]any)
		if b["downloadedBytes"] != float64(14000) || b["uploadedBytes"] != float64(5000) ||
			b["filesAdded"] != float64(6) || b["sessionCount"] != float64(1) || b["secondsActive"] != float64(125) {
			t.Fatalf("%s = %v", key, b)
		}
	}
	if id, ok := h.ids.ID(tAct.GID); !ok || id != 1 {
		t.Fatalf("session-stats did not sync IDMap: (%d, %v)", id, ok)
	}
	if _, ok := h.ids.ID(tHTTP.GID); ok {
		t.Fatalf("HTTP task leaked into IDMap")
	}
}

func TestFreeSpace_PathValidationAndDiskSpaceFunc(t *testing.T) {
	defer goleak.VerifyNone(t)

	validInput, wantCanonical := "/downloads/", "/downloads"
	if runtime.GOOS == "windows" {
		validInput, wantCanonical = `C:/Downloads/`, `C:\Downloads`
	}

	var queriedDir string
	var diskBytes uint64 = 9876543210
	var diskErr error
	h, err := newHandlerWithBackend(Config{
		DiskSpaceFunc: func(_ context.Context, dir string) (uint64, error) {
			queriedDir = dir
			return diskBytes, diskErr
		},
	}, &fakeSessionBackend{})
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"free-space","arguments":{"path":%q}}`, validInput))
	if out["result"] != "success" {
		t.Fatalf("free-space result = %v", out)
	}
	args := out["arguments"].(map[string]any)
	if queriedDir != wantCanonical || args["path"] != wantCanonical || args["size-bytes"] != float64(9876543210) {
		t.Fatalf("free-space = (queried=%q, args=%v)", queriedDir, args)
	}

	// Clamp uint64 > MaxInt64 safely.
	diskBytes = math.MaxUint64
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"free-space","arguments":{"path":%q}}`, validInput))
	if out["result"] != "success" || out["arguments"].(map[string]any)["size-bytes"] != float64(math.MaxInt64) {
		t.Fatalf("clamped free-space = %v", out)
	}

	// Invalid paths fail closed before calling DiskSpaceFunc.
	queriedDir = ""
	for _, badPayload := range []string{
		`{"method":"free-space","arguments":{"path":""}}`,
		`{"method":"free-space","arguments":{"path":"relative/dir"}}`,
		`{"method":"free-space","arguments":{"path":"/downloads/../etc"}}`,
		`{"method":"free-space","arguments":{"path":"/downloads\u0000bad"}}`,
	} {
		_, errOut := mustCallSessionRPC(t, h, badPayload)
		if !strings.HasPrefix(errOut["result"].(string), "invalid path:") {
			t.Errorf("free-space(%s) result = %q, want invalid path prefix", badPayload, errOut["result"])
		}
	}
	if queriedDir != "" {
		t.Fatalf("DiskSpaceFunc should not have been called for invalid paths, got %q", queriedDir)
	}

	// DiskSpaceFunc error propagates through MapEngineError.
	diskErr = engine.ErrNotFound
	_, errOut := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"free-space","arguments":{"path":%q}}`, validInput))
	if !strings.HasPrefix(errOut["result"].(string), "not found:") {
		t.Fatalf("disk error result = %q, want not found", errOut["result"])
	}

	// Nil DiskSpaceFunc fails closed cleanly.
	hNoDisk, err := newHandlerWithBackend(Config{}, &fakeSessionBackend{})
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	_, errOut = mustCallSessionRPC(t, hNoDisk, fmt.Sprintf(`{"method":"free-space","arguments":{"path":%q}}`, validInput))
	if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
		t.Fatalf("nil diskSpace result = %q, want bad request", errOut["result"])
	}
}
