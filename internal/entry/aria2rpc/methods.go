package aria2rpc

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func (h *Handler) dispatchMethod(
	ctx context.Context,
	method string,
	params []jsontext.Value,
	call rpcCallContext,
) (any, *rpcError) {
	switch method {
	case "system.multicall":
		return h.handleSystemMulticall(ctx, params, call)
	case "system.listMethods":
		return h.handleSystemListMethods(params)
	case "system.listNotifications":
		return h.handleSystemListNotifications(params)
	}
	if !strings.HasPrefix(method, "aria2.") {
		return nil, newRPCErr(CodeMethodNotFound, "Method not found: "+method)
	}
	methodParams, callerAuthed, authErr := h.authorizeAria2Call(params, call)
	if authErr != nil {
		return nil, authErr
	}
	return h.dispatchAria2Method(ctx, method, methodParams, call.hooks, callerAuthed)
}

func (h *Handler) dispatchAria2Method(ctx context.Context, method string, params []jsontext.Value, hooks *postWriteHooks, callerAuthed bool) (any, *rpcError) {
	if res, rpcErr, ok := h.dispatchAria2TaskLifecycle(ctx, method, params, hooks); ok {
		return res, rpcErr
	}
	if res, rpcErr, ok := h.dispatchAria2Inspection(ctx, method, params); ok {
		return res, rpcErr
	}
	if res, rpcErr, ok := h.dispatchAria2OptionsAndMeta(ctx, method, params, callerAuthed); ok {
		return res, rpcErr
	}
	return nil, newRPCErr(CodeMethodNotFound, "Method not found: "+method)
}

func (h *Handler) dispatchAria2TaskLifecycle(ctx context.Context, method string, params []jsontext.Value, hooks *postWriteHooks) (any, *rpcError, bool) {
	switch method {
	case "aria2.addUri":
		res, err := h.rpcAddURI(ctx, params)
		return res, err, true
	case "aria2.addTorrent":
		res, err := h.rpcAddTorrent(ctx, params)
		return res, err, true
	case "aria2.addMetalink":
		res, err := h.rpcAddMetalink(ctx, params)
		return res, err, true
	case "aria2.pause":
		res, err := h.rpcTaskControl(ctx, params, func(c context.Context, id task.TaskID) error { return h.backend.Pause(c, id, engine.PauseOptions{}) })
		return res, err, true
	case "aria2.forcePause":
		res, err := h.rpcTaskControl(ctx, params, func(c context.Context, id task.TaskID) error {
			return h.backend.Pause(c, id, engine.PauseOptions{Force: true})
		})
		return res, err, true
	case "aria2.pauseAll":
		res, err := h.rpcGlobalControl(ctx, params, "aria2.pauseAll", func(c context.Context) error { return h.backend.PauseAll(c, engine.PauseOptions{}) })
		return res, err, true
	case "aria2.forcePauseAll":
		res, err := h.rpcGlobalControl(ctx, params, "aria2.forcePauseAll", func(c context.Context) error { return h.backend.PauseAll(c, engine.PauseOptions{Force: true}) })
		return res, err, true
	case "aria2.unpause":
		res, err := h.rpcTaskControl(ctx, params, h.backend.Resume)
		return res, err, true
	case "aria2.unpauseAll":
		res, err := h.rpcGlobalControl(ctx, params, "aria2.unpauseAll", h.backend.ResumeAll)
		return res, err, true
	case "aria2.remove":
		res, err := h.rpcTaskRemove(ctx, params, "aria2.remove", false)
		return res, err, true
	case "aria2.forceRemove":
		res, err := h.rpcTaskRemove(ctx, params, "aria2.forceRemove", true)
		return res, err, true
	case "aria2.removeDownloadResult":
		res, err := h.rpcRemoveDownloadResult(ctx, params)
		return res, err, true
	case "aria2.purgeDownloadResult":
		res, err := h.rpcPurgeDownloadResult(ctx, params)
		return res, err, true
	case "aria2.changePosition":
		res, err := h.rpcChangePosition(ctx, params)
		return res, err, true
	case "aria2.changeUri":
		res, err := h.rpcChangeURI(ctx, params)
		return res, err, true
	case "aria2.shutdown":
		res, err := h.rpcShutdown(params, hooks, false)
		return res, err, true
	case "aria2.forceShutdown":
		res, err := h.rpcShutdown(params, hooks, true)
		return res, err, true
	default:
		return nil, nil, false
	}
}

func (h *Handler) dispatchAria2Inspection(ctx context.Context, method string, params []jsontext.Value) (any, *rpcError, bool) {
	switch method {
	case "aria2.tellActive":
		res, err := h.rpcTellActive(ctx, params)
		return res, err, true
	case "aria2.tellWaiting":
		res, err := h.rpcTellWaiting(ctx, params)
		return res, err, true
	case "aria2.tellStopped":
		res, err := h.rpcTellStopped(ctx, params)
		return res, err, true
	case "aria2.tellStatus":
		res, err := h.rpcTellStatus(ctx, params)
		return res, err, true
	case "aria2.getGlobalStat":
		res, err := h.rpcGetGlobalStat(ctx, params)
		return res, err, true
	case "aria2.getFiles":
		res, err := h.rpcGetFiles(ctx, params)
		return res, err, true
	case "aria2.getUris":
		res, err := h.rpcGetUris(ctx, params)
		return res, err, true
	case "aria2.getPeers":
		res, err := h.rpcGetPeers(ctx, params)
		return res, err, true
	case "aria2.getServers":
		res, err := h.rpcGetServers(ctx, params)
		return res, err, true
	default:
		return nil, nil, false
	}
}

func (h *Handler) dispatchAria2OptionsAndMeta(ctx context.Context, method string, params []jsontext.Value, callerAuthed bool) (any, *rpcError, bool) {
	switch method {
	case "aria2.getVersion":
		res, err := h.rpcGetVersion(params)
		return res, err, true
	case "aria2.getGlobalOption":
		res, err := h.rpcGetGlobalOption(ctx, params)
		return res, err, true
	case "aria2.getOption":
		res, err := h.rpcGetOption(ctx, params)
		return res, err, true
	case "aria2.changeOption":
		res, err := h.rpcChangeOption(ctx, params)
		return res, err, true
	case "aria2.changeGlobalOption":
		res, err := h.rpcChangeGlobalOption(ctx, params, callerAuthed)
		return res, err, true
	default:
		return nil, nil, false
	}
}

func (h *Handler) rpcAddURI(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 3 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.addUri expects 1 to 3 parameters")
	}
	uris, rpcErr := decodeStringSliceParam(params[0], "uris")
	if rpcErr != nil {
		return nil, rpcErr
	}
	var opts option.TaskOptions
	var paused bool
	if len(params) >= 2 && params[1].Kind() != 'n' {
		rawOpts, err := decodeObjectParam(params[1], "options")
		if err != nil {
			return nil, err
		}
		mapped, startPaused, mapErr := extractTaskAddOptions(rawOpts)
		if mapErr != nil {
			return nil, engineRPCErr(mapErr)
		}
		opts = mapped
		paused = startPaused
	}
	posOpt, rpcErr := decodeOptionalPositionParam(params, 2)
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := h.backend.AddURI(ctx, engine.AddURIRequest{
		URIs:     uris,
		Options:  opts,
		Position: posOpt,
		Paused:   paused,
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return t.ID.String(), nil
}

func (h *Handler) rpcAddTorrent(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 4 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.addTorrent expects 1 to 4 parameters")
	}
	metaBlob, rpcErr := h.decodeBase64PayloadParam(params[0], "torrent")
	if rpcErr != nil {
		return nil, rpcErr
	}
	var uris []string
	if len(params) >= 2 && params[1].Kind() != 'n' {
		parsedURIs, err := decodeStringSliceParam(params[1], "uris")
		if err != nil {
			return nil, err
		}
		uris = parsedURIs
	}
	var opts option.TaskOptions
	var paused bool
	if len(params) >= 3 && params[2].Kind() != 'n' {
		rawOpts, err := decodeObjectParam(params[2], "options")
		if err != nil {
			return nil, err
		}
		mapped, startPaused, mapErr := extractTaskAddOptions(rawOpts)
		if mapErr != nil {
			return nil, engineRPCErr(mapErr)
		}
		opts = mapped
		paused = startPaused
	}
	posOpt, rpcErr := decodeOptionalPositionParam(params, 3)
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := h.backend.AddTorrent(ctx, engine.AddTorrentRequest{
		MetaBlob: metaBlob,
		URIs:     uris,
		Options:  opts,
		Position: posOpt,
		Paused:   paused,
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return t.ID.String(), nil
}

func (h *Handler) rpcTaskControl(
	ctx context.Context,
	params []jsontext.Value,
	op func(ctx context.Context, id task.TaskID) error,
) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "expected exactly 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	if err := op(ctx, id); err != nil {
		return nil, engineRPCErr(err)
	}
	return id.String(), nil
}

func (h *Handler) rpcTaskRemove(ctx context.Context, params []jsontext.Value, method string, force bool) (any, *rpcError) {
	id, rpcErr := decodeRemoveGIDParams(params, method)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if _, err := h.backend.Remove(ctx, id, engine.RemoveOptions{Force: force}); err != nil {
		return nil, engineRPCErr(err)
	}
	return id.String(), nil
}

func (h *Handler) rpcRemoveDownloadResult(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	id, rpcErr := decodeRemoveGIDParams(params, "aria2.removeDownloadResult")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if _, err := h.backend.Remove(ctx, id, engine.RemoveOptions{OnlyIfStopped: true, Purge: true}); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

// decodeRemoveGIDParams tolerates an ignored trailing bool/null (e.g. Chrome Aria2 Explorer's removeFile arg) to match aria2c without deleting local files over RPC.
func decodeRemoveGIDParams(params []jsontext.Value, method string) (task.TaskID, *rpcError) {
	if len(params) < 1 || len(params) > 2 {
		return 0, newRPCErr(CodeInvalidParams, method+" expects 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return 0, rpcErr
	}
	if len(params) == 2 {
		switch params[1].Kind() {
		case 't', 'f', 'n':
		default:
			return 0, newRPCErr(CodeInvalidParams, method+" optional second parameter must be a boolean or null")
		}
	}
	return id, nil
}

func (h *Handler) rpcPurgeDownloadResult(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.purgeDownloadResult takes no parameters")
	}
	if _, err := h.backend.PurgeStopped(ctx); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

func (h *Handler) rpcGetOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getOption expects 1 gid parameter")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	eff, err := h.backend.EffectiveOptions(ctx, id)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapEffectiveTaskOptionsToAria2(eff), nil
}

func (h *Handler) rpcGlobalControl(
	ctx context.Context,
	params []jsontext.Value,
	method string,
	op func(ctx context.Context) error,
) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, method+" takes no parameters")
	}
	if err := op(ctx); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

func (h *Handler) rpcShutdown(params []jsontext.Value, hooks *postWriteHooks, force bool) (any, *rpcError) {
	if len(params) != 0 {
		method := "aria2.shutdown"
		if force {
			method = "aria2.forceShutdown"
		}
		return nil, newRPCErr(CodeInvalidParams, method+" takes no parameters")
	}
	if !h.allowShutdownEnabled() {
		return nil, unauthorizedRPCErr()
	}
	h.scheduleShutdownCallback(hooks, force)
	return "OK", nil
}

func (h *Handler) rpcChangeOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 2 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changeOption expects gid and options parameters")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	rawOpts, rpcErr := decodeObjectParam(params[1], "options")
	if rpcErr != nil {
		return nil, rpcErr
	}
	patch, err := MapAria2ToTaskOptionsPatch(rawOpts)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	if err := h.backend.PatchOptions(ctx, id, patch); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

func (h *Handler) rpcChangePosition(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 3 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changePosition expects gid, pos, and how parameters")
	}
	id, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	pos, rpcErr := decodeIntParam(params[1], "pos")
	if rpcErr != nil {
		return nil, rpcErr
	}
	howRaw, rpcErr := decodeStringParam(params[2], "how")
	if rpcErr != nil {
		return nil, rpcErr
	}
	origin, rpcErr := parseQueueMoveOrigin(howRaw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	newPos, err := h.backend.MovePosition(ctx, id, pos, origin)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return newPos, nil
}

func parseQueueMoveOrigin(raw string) (engine.QueueMoveOrigin, *rpcError) {
	switch raw {
	case "POS_SET":
		return engine.QueueStart, nil
	case "POS_CUR":
		return engine.QueueCurrent, nil
	case "POS_END":
		return engine.QueueEnd, nil
	default:
		return engine.QueueMoveOriginInvalid, newRPCErr(CodeInvalidParams, "how must be POS_SET, POS_CUR, or POS_END")
	}
}

func decodeStringParam(raw jsontext.Value, name string) (string, *rpcError) {
	if raw.Kind() != '"' {
		return "", newRPCErr(CodeInvalidParams, name+" must be a string")
	}
	var s string
	if err := jsonv2.Unmarshal(raw, &s); err != nil {
		return "", newRPCErr(CodeInvalidParams, "invalid "+name+" string")
	}
	return s, nil
}

func decodeIntParam(raw jsontext.Value, name string) (int, *rpcError) {
	switch raw.Kind() {
	case '0':
		var n int
		if err := jsonv2.Unmarshal(raw, &n); err != nil {
			return 0, newRPCErr(CodeInvalidParams, name+" must be an integer")
		}
		return n, nil
	case '"':
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err != nil {
			return 0, newRPCErr(CodeInvalidParams, name+" must be an integer")
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, newRPCErr(CodeInvalidParams, name+" must be an integer")
		}
		return n, nil
	default:
		return 0, newRPCErr(CodeInvalidParams, name+" must be an integer")
	}
}

func decodeStringSliceParam(raw jsontext.Value, name string) ([]string, *rpcError) {
	if raw.Kind() != '[' {
		return nil, newRPCErr(CodeInvalidParams, name+" must be a string array")
	}
	var rawItems []jsontext.Value
	if err := jsonv2.Unmarshal(raw, &rawItems); err != nil {
		return nil, newRPCErr(CodeInvalidParams, name+" must be a string array")
	}
	out := make([]string, len(rawItems))
	for i, item := range rawItems {
		if item.Kind() != '"' {
			return nil, newRPCErr(CodeInvalidParams, name+" elements must be strings")
		}
		var s string
		if err := jsonv2.Unmarshal(item, &s); err != nil {
			return nil, newRPCErr(CodeInvalidParams, name+" elements must be strings")
		}
		out[i] = s
	}
	return out, nil
}

func decodeOptionalPositionParam(params []jsontext.Value, idx int) (algebraic.Option[int], *rpcError) {
	if len(params) <= idx || params[idx].Kind() == 'n' {
		return algebraic.None[int](), nil
	}
	pos, rpcErr := decodeIntParam(params[idx], "position")
	if rpcErr != nil {
		return algebraic.None[int](), rpcErr
	}
	if pos < 0 {
		return algebraic.None[int](), newRPCErr(CodeInvalidParams, "position must be non-negative")
	}
	return algebraic.Some(pos), nil
}

func decodeOptionalKeysParam(params []jsontext.Value, idx int) ([]string, *rpcError) {
	if len(params) <= idx || params[idx].Kind() == 'n' {
		return nil, nil
	}
	return decodeStringSliceParam(params[idx], "keys")
}

func decodeObjectParam(raw jsontext.Value, name string) (map[string]any, *rpcError) {
	if raw.Kind() != '{' {
		return nil, newRPCErr(CodeInvalidParams, name+" must be an object")
	}
	var out map[string]any
	if err := jsonv2.Unmarshal(raw, &out); err != nil {
		return nil, newRPCErr(CodeInvalidParams, "invalid "+name+" object")
	}
	if out == nil {
		out = make(map[string]any)
	}
	return out, nil
}
