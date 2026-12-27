package aria2rpc

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

// parseAria2GID enforces the Aria2 16-hex GID contract:
// non-16-hex or all-zero -> ErrInvalidTaskID (28); valid 16-hex with high nibble '8'..'f' -> ErrNotFound (3); '0'..'7' -> TaskID.
func parseAria2GID(raw string) (task.TaskID, error) {
	if len(raw) != task.TaskIDHexLen {
		return 0, fmt.Errorf("%w: gid length %d, want %d", engine.ErrInvalidTaskID, len(raw), task.TaskIDHexLen)
	}
	allZero := true
	for i := range task.TaskIDHexLen {
		c := raw[i]
		isDigit := c >= '0' && c <= '9'
		isHex := c >= 'a' && c <= 'f'
		if !isDigit && !isHex {
			return 0, fmt.Errorf("%w: gid must be lowercase hex", engine.ErrInvalidTaskID)
		}
		if c != '0' {
			allZero = false
		}
	}
	if allZero {
		return 0, fmt.Errorf("%w: all-zero gid is reserved", engine.ErrInvalidTaskID)
	}
	if raw[0] >= '8' && raw[0] <= 'f' {
		return 0, fmt.Errorf("%w: gid %s", engine.ErrNotFound, raw)
	}
	id, err := task.ParseTaskID(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", engine.ErrInvalidTaskID, err)
	}
	return id, nil
}

func decodeGIDParam(raw jsontext.Value) (task.TaskID, *rpcError) {
	s, rpcErr := decodeStringParam(raw, "gid")
	if rpcErr != nil {
		return 0, rpcErr
	}
	id, err := parseAria2GID(s)
	if err != nil {
		return 0, engineRPCErr(err)
	}
	return id, nil
}

// paginateAria2 implements Aria2 tellWaiting/tellStopped offset/num pagination:
// offset >= 0 slices forward; offset < 0 starts at len(items)+offset and walks backward.
func paginateAria2[T any](items []T, offset, num int) []T {
	n := len(items)
	if num <= 0 || n == 0 {
		return []T{}
	}
	if offset >= 0 {
		if offset >= n {
			return []T{}
		}
		take := min(num, n-offset)
		return slices.Clone(items[offset : offset+take])
	}
	if offset < -n {
		return []T{}
	}
	start := n + offset
	take := min(num, start+1)
	out := make([]T, take)
	for i := range take {
		out[i] = items[start-i]
	}
	return out
}

func (h *Handler) rpcTellActive(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) > 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.tellActive expects 0 or 1 parameters")
	}
	keys, rpcErr := decodeOptionalKeysParam(params, 0)
	if rpcErr != nil {
		return nil, rpcErr
	}
	res, err := h.backend.Search(ctx, engine.TaskFilter{
		States: []task.TaskStateKind{
			task.StateResolving,
			task.StateActive,
			task.StateVerifying,
			task.StateFinalizing,
			task.StateSeeding,
		},
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return h.mapTaskSliceStatus(ctx, res.Items, keys)
}

func (h *Handler) rpcTellWaiting(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	offset, num, keys, rpcErr := decodePagedTellParams(params)
	if rpcErr != nil {
		return nil, rpcErr
	}
	res, err := h.backend.Search(ctx, engine.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	items := slices.Clone(res.Items)
	slices.SortFunc(items, func(a, b *task.Task) int {
		if c := cmp.Compare(a.QueueOrder, b.QueueOrder); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return h.mapTaskSliceStatus(ctx, paginateAria2(items, offset, num), keys)
}

func (h *Handler) rpcTellStopped(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	offset, num, keys, rpcErr := decodePagedTellParams(params)
	if rpcErr != nil {
		return nil, rpcErr
	}
	res, err := h.backend.Search(ctx, engine.TaskFilter{
		States: []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved},
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	items := slices.Clone(res.Items)
	slices.SortFunc(items, compareStoppedTasks)
	return h.mapTaskSliceStatus(ctx, paginateAria2(items, offset, num), keys)
}

func compareStoppedTasks(a, b *task.Task) int {
	ta := a.CompletedAt.OrElse(a.UpdatedAt)
	tb := b.CompletedAt.OrElse(b.UpdatedAt)
	if c := ta.Compare(tb); c != 0 {
		return c
	}
	aHas, bHas := a.CompletedAt.IsSome(), b.CompletedAt.IsSome()
	if aHas != bHas {
		if aHas {
			return 1
		}
		return -1
	}
	if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

func decodePagedTellParams(params []jsontext.Value) (offset, num int, keys []string, rpcErr *rpcError) {
	if len(params) < 2 || len(params) > 3 {
		return 0, 0, nil, newRPCErr(CodeInvalidParams, "expected offset, num, and optional keys parameters")
	}
	offset, rpcErr = decodeIntParam(params[0], "offset")
	if rpcErr != nil {
		return 0, 0, nil, rpcErr
	}
	num, rpcErr = decodeIntParam(params[1], "num")
	if rpcErr != nil {
		return 0, 0, nil, rpcErr
	}
	if num < 0 {
		return 0, 0, nil, newRPCErr(CodeInvalidParams, "num must be non-negative")
	}
	keys, rpcErr = decodeOptionalKeysParam(params, 2)
	if rpcErr != nil {
		return 0, 0, nil, rpcErr
	}
	return offset, num, keys, nil
}

func (h *Handler) rpcTellStatus(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 2 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.tellStatus expects 1 or 2 parameters")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	keys, rpcErr := decodeOptionalKeysParam(params, 1)
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := h.backend.GetTask(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	trackers, err := h.lookupTaskTrackers(ctx, t, keys)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	statusObj, err := mapTaskStatusWithTrackers(t, keys, trackers)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return statusObj, nil
}

func (h *Handler) mapTaskSliceStatus(ctx context.Context, tasks []*task.Task, keys []string) ([]map[string]any, *rpcError) {
	out := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		trackers, err := h.lookupTaskTrackers(ctx, t, keys)
		if err != nil {
			return nil, engineRPCErr(err)
		}
		m, err := mapTaskStatusWithTrackers(t, keys, trackers)
		if err != nil {
			return nil, engineRPCErr(err)
		}
		out = append(out, m)
	}
	return out, nil
}

func (h *Handler) lookupTaskTrackers(ctx context.Context, t *task.Task, keys []string) ([]engine.TrackerInfo, error) {
	if h == nil || t == nil || t.Protocol != task.ProtocolBitTorrent {
		return nil, nil
	}
	if len(keys) > 0 && !slices.Contains(keys, "bittorrent") {
		return nil, nil
	}
	switch t.State {
	case task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
	case task.StatePending, task.StateResolving, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: invalid task state %v", engine.ErrIllegalState, t.State)
	}
	trs, err := h.backend.Trackers(ctx, t.ID)
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return trs, nil
}

func (h *Handler) rpcGetGlobalStat(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getGlobalStat takes no parameters")
	}
	stat, err := h.backend.GlobalStat(ctx)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapGlobalStat(stat), nil
}

func (h *Handler) rpcGetVersion(params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getVersion takes no parameters")
	}
	return VersionDTO{
		Version:         h.buildVersion,
		EnabledFeatures: h.enabledFeatures(),
	}, nil
}

func (h *Handler) enabledFeatures() []string {
	features := make([]string, 0, 7)
	features = append(features, "Async DNS", "HTTPS", "Message Digest", "Metalink")
	protos := h.backend.EnabledProtocols()
	if slices.Contains(protos, task.ProtocolBitTorrent) {
		features = append(features, "BitTorrent")
	}
	if !h.runtimeConfig().disableIPv6 {
		features = append(features, "IPv6")
	}
	if slices.Contains(protos, task.ProtocolSFTP) {
		features = append(features, "SFTP")
	}
	slices.Sort(features)
	return features
}

func (h *Handler) rpcGetFiles(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getFiles expects 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := h.backend.GetTask(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapTaskFiles(t), nil
}

func (h *Handler) rpcGetUris(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getUris expects 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := h.backend.GetTask(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapTaskURIs(t.URIs, t.State), nil
}

func (h *Handler) rpcGetPeers(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getPeers expects 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	peers, err := h.backend.GetPeers(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapPeers(peers), nil
}

func (h *Handler) rpcGetServers(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getServers expects 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	servers, err := h.backend.GetServers(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapFileServers(servers), nil
}

func (h *Handler) rpcChangeURI(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	id, fileIndex, delURIs, addURIs, posOpt, rpcErr := decodeChangeURIParams(params)
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := h.backend.GetTask(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	if err := validateChangeURITask(t, fileIndex); err != nil {
		return nil, engineRPCErr(err)
	}
	if err := validateChangeURIList(delURIs); err != nil {
		return nil, engineRPCErr(err)
	}
	if err := validateChangeURIList(addURIs); err != nil {
		return nil, engineRPCErr(err)
	}
	nextURIs, deleted, added := applyURIMutation(t.URIs, delURIs, addURIs, posOpt)
	if len(nextURIs) == 0 && !taskCanHaveEmptyURIs(t) {
		return nil, engineRPCErr(fmt.Errorf("%w: task must retain at least one URI", engine.ErrInvalidURI))
	}
	if deleted == 0 && added == 0 {
		return [2]int{0, 0}, nil
	}
	if err := h.backend.UpdateURIs(ctx, id, nextURIs); err != nil {
		return nil, engineRPCErr(err)
	}
	return [2]int{deleted, added}, nil
}

func decodeChangeURIParams(params []jsontext.Value) (
	id task.TaskID,
	fileIndex int,
	delURIs, addURIs []string,
	posOpt algebraic.Option[int],
	rpcErr *rpcError,
) {
	if len(params) < 4 || len(params) > 5 {
		return 0, 0, nil, nil, algebraic.None[int](), newRPCErr(CodeInvalidParams, "aria2.changeUri expects 4 or 5 parameters")
	}
	id, rpcErr = decodeGIDParam(params[0])
	if rpcErr != nil {
		return 0, 0, nil, nil, algebraic.None[int](), rpcErr
	}
	fileIndex, rpcErr = decodeIntParam(params[1], "fileIndex")
	if rpcErr != nil {
		return 0, 0, nil, nil, algebraic.None[int](), rpcErr
	}
	if fileIndex < 1 {
		return 0, 0, nil, nil, algebraic.None[int](), newRPCErr(CodeInvalidParams, "fileIndex must be >= 1")
	}
	delURIs, rpcErr = decodeStringSliceParam(params[2], "delUris")
	if rpcErr != nil {
		return 0, 0, nil, nil, algebraic.None[int](), rpcErr
	}
	addURIs, rpcErr = decodeStringSliceParam(params[3], "addUris")
	if rpcErr != nil {
		return 0, 0, nil, nil, algebraic.None[int](), rpcErr
	}
	posOpt, rpcErr = decodeOptionalPositionParam(params, 4)
	if rpcErr != nil {
		return 0, 0, nil, nil, algebraic.None[int](), rpcErr
	}
	return id, fileIndex, delURIs, addURIs, posOpt, nil
}

func validateChangeURITask(t *task.Task, fileIndex int) error {
	if t == nil {
		return fmt.Errorf("%w: missing task", engine.ErrNotFound)
	}
	switch t.State {
	case task.StateFinalizing:
		return fmt.Errorf("%w: cannot change URIs while finalizing", engine.ErrNotInterruptible)
	case task.StateCompleted, task.StateRemoved:
		return fmt.Errorf("%w: cannot change URIs of stopped task", engine.ErrIllegalState)
	}
	if (len(t.Files) == 0 && fileIndex != 1) || (len(t.Files) > 0 && fileIndex > len(t.Files)) {
		return fmt.Errorf("%w: fileIndex %d out of range", engine.ErrInvalidOption, fileIndex)
	}
	return nil
}

func validateChangeURIList(uris []string) error {
	for _, u := range uris {
		if err := task.ValidateRawURI(u); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrInvalidURI, err)
		}
	}
	return nil
}

func taskCanHaveEmptyURIs(t *task.Task) bool {
	return t.Protocol == task.ProtocolBitTorrent && (t.InfoHash.IsSome() || len(t.MetaBlob) > 0)
}

func applyURIMutation(cur, delURIs, addURIs []string, position algebraic.Option[int]) (next []string, deleted, added int) {
	remaining := slices.Clone(cur)
	for _, target := range delURIs {
		if idx := slices.Index(remaining, target); idx >= 0 {
			remaining = slices.Delete(remaining, idx, idx+1)
			deleted++
		}
	}
	added = len(addURIs)
	if added > 0 {
		insertAt := len(remaining)
		if pos, ok := position.Get(); ok && pos < insertAt {
			insertAt = max(pos, 0)
		}
		out := make([]string, 0, len(remaining)+added)
		out = append(out, remaining[:insertAt]...)
		out = append(out, addURIs...)
		out = append(out, remaining[insertAt:]...)
		remaining = out
	}
	return remaining, deleted, added
}
