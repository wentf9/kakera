package aria2rpc

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func (s *Server) dispatchMethod(
	ctx context.Context,
	method string,
	params []jsontext.Value,
	call rpcCallContext,
) (any, *rpcError) {
	switch method {
	case "system.multicall":
		return s.handleSystemMulticall(ctx, params, call)
	case "system.listMethods":
		return s.handleSystemListMethods(params)
	case "system.listNotifications":
		return s.handleSystemListNotifications(params)
	}
	if !strings.HasPrefix(method, "aria2.") {
		return nil, newRPCErr(CodeMethodNotFound, "Method not found: "+method)
	}
	methodParams, authErr := s.authorizeAria2Call(params, call)
	if authErr != nil {
		return nil, authErr
	}
	return s.dispatchAria2Method(ctx, method, methodParams, call.hooks)
}

func (s *Server) dispatchAria2Method(ctx context.Context, method string, params []jsontext.Value, hooks *postWriteHooks) (any, *rpcError) {
	if res, rpcErr, ok := s.dispatchAria2TaskLifecycle(ctx, method, params, hooks); ok {
		return res, rpcErr
	}
	if res, rpcErr, ok := s.dispatchAria2Inspection(ctx, method, params); ok {
		return res, rpcErr
	}
	if res, rpcErr, ok := s.dispatchAria2OptionsAndMeta(ctx, method, params); ok {
		return res, rpcErr
	}
	return nil, newRPCErr(CodeMethodNotFound, "Method not found: "+method)
}

func (s *Server) dispatchAria2TaskLifecycle(ctx context.Context, method string, params []jsontext.Value, hooks *postWriteHooks) (any, *rpcError, bool) {
	switch method {
	case "aria2.addUri":
		res, err := s.rpcAddURI(ctx, params)
		return res, err, true
	case "aria2.addTorrent":
		res, err := s.rpcAddTorrent(ctx, params)
		return res, err, true
	case "aria2.addMetalink":
		res, err := s.rpcAddMetalink(ctx, params)
		return res, err, true
	case "aria2.pause":
		res, err := s.rpcTaskControl(ctx, params, s.backend.Pause)
		return res, err, true
	case "aria2.forcePause":
		res, err := s.rpcTaskControl(ctx, params, s.backend.ForcePause)
		return res, err, true
	case "aria2.pauseAll":
		res, err := s.rpcGlobalControl(ctx, params, "aria2.pauseAll", s.backend.PauseAll)
		return res, err, true
	case "aria2.forcePauseAll":
		res, err := s.rpcGlobalControl(ctx, params, "aria2.forcePauseAll", s.backend.ForcePauseAll)
		return res, err, true
	case "aria2.unpause":
		res, err := s.rpcTaskControl(ctx, params, s.backend.Unpause)
		return res, err, true
	case "aria2.unpauseAll":
		res, err := s.rpcGlobalControl(ctx, params, "aria2.unpauseAll", s.backend.UnpauseAll)
		return res, err, true
	case "aria2.remove":
		res, err := s.rpcTaskRemove(ctx, params, "aria2.remove", s.backend.Remove)
		return res, err, true
	case "aria2.forceRemove":
		res, err := s.rpcTaskRemove(ctx, params, "aria2.forceRemove", s.backend.ForceRemove)
		return res, err, true
	case "aria2.removeDownloadResult":
		res, err := s.rpcRemoveDownloadResult(ctx, params)
		return res, err, true
	case "aria2.purgeDownloadResult":
		res, err := s.rpcPurgeDownloadResult(ctx, params)
		return res, err, true
	case "aria2.changePosition":
		res, err := s.rpcChangePosition(ctx, params)
		return res, err, true
	case "aria2.changeUri":
		res, err := s.rpcChangeURI(ctx, params)
		return res, err, true
	case "aria2.shutdown":
		res, err := s.rpcShutdown(params, hooks, false)
		return res, err, true
	case "aria2.forceShutdown":
		res, err := s.rpcShutdown(params, hooks, true)
		return res, err, true
	default:
		return nil, nil, false
	}
}

func (s *Server) dispatchAria2Inspection(ctx context.Context, method string, params []jsontext.Value) (any, *rpcError, bool) {
	switch method {
	case "aria2.tellActive":
		res, err := s.rpcTellActive(ctx, params)
		return res, err, true
	case "aria2.tellWaiting":
		res, err := s.rpcTellPaged(ctx, params, s.backend.TellWaiting)
		return res, err, true
	case "aria2.tellStopped":
		res, err := s.rpcTellPaged(ctx, params, s.backend.TellStopped)
		return res, err, true
	case "aria2.tellStatus":
		res, err := s.rpcTellStatus(ctx, params)
		return res, err, true
	case "aria2.getGlobalStat":
		res, err := s.rpcGetGlobalStat(ctx, params)
		return res, err, true
	case "aria2.getFiles":
		res, err := s.rpcGetFiles(ctx, params)
		return res, err, true
	case "aria2.getUris":
		res, err := s.rpcGetUris(ctx, params)
		return res, err, true
	case "aria2.getPeers":
		res, err := s.rpcGetPeers(ctx, params)
		return res, err, true
	case "aria2.getServers":
		res, err := s.rpcGetServers(ctx, params)
		return res, err, true
	default:
		return nil, nil, false
	}
}

func (s *Server) dispatchAria2OptionsAndMeta(ctx context.Context, method string, params []jsontext.Value) (any, *rpcError, bool) {
	switch method {
	case "aria2.getVersion":
		res, err := s.rpcGetVersion(params)
		return res, err, true
	case "aria2.getGlobalOption":
		res, err := s.rpcGetGlobalOption(ctx, params)
		return res, err, true
	case "aria2.getOption":
		res, err := s.rpcGetOption(ctx, params)
		return res, err, true
	case "aria2.changeOption":
		res, err := s.rpcChangeOption(ctx, params)
		return res, err, true
	case "aria2.changeGlobalOption":
		res, err := s.rpcChangeGlobalOption(ctx, params)
		return res, err, true
	default:
		return nil, nil, false
	}
}

func (s *Server) rpcAddURI(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 3 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.addUri expects 1 to 3 parameters")
	}
	uris, rpcErr := decodeStringSliceParam(params[0], "uris")
	if rpcErr != nil {
		return nil, rpcErr
	}
	var opts option.TaskOptionLayer
	var paused bool
	if len(params) >= 2 && params[1].Kind() != 'n' {
		rawOpts, err := decodeObjectParam(params[1], "options")
		if err != nil {
			return nil, err
		}
		if err := s.rejectTaskRuntimeOptions(rawOpts); err != nil {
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
	t, err := s.backend.AddURI(ctx, engine.AddURIRequest{
		URIs:     uris,
		Options:  opts,
		Position: posOpt,
		Paused:   paused,
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return t.GID.String(), nil
}

func (s *Server) rpcAddTorrent(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 4 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.addTorrent expects 1 to 4 parameters")
	}
	metaBlob, rpcErr := s.decodeBase64PayloadParam(params[0], "torrent")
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
	var opts option.TaskOptionLayer
	var paused bool
	if len(params) >= 3 && params[2].Kind() != 'n' {
		rawOpts, err := decodeObjectParam(params[2], "options")
		if err != nil {
			return nil, err
		}
		if err := s.rejectTaskRuntimeOptions(rawOpts); err != nil {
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
	t, err := s.backend.AddTorrent(ctx, engine.AddTorrentRequest{
		MetaBlob: metaBlob,
		URIs:     uris,
		Options:  opts,
		Position: posOpt,
		Paused:   paused,
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return t.GID.String(), nil
}

func (s *Server) rpcTellActive(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) > 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.tellActive expects 0 or 1 parameters")
	}
	keys, rpcErr := decodeOptionalKeysParam(params, 0)
	if rpcErr != nil {
		return nil, rpcErr
	}
	tasks, err := s.backend.TellActive(ctx)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return s.mapTaskSliceStatus(tasks, keys)
}

func (s *Server) rpcTellPaged(
	ctx context.Context,
	params []jsontext.Value,
	fetch func(ctx context.Context, offset, num int) ([]*task.Task, error),
) (any, *rpcError) {
	if len(params) < 2 || len(params) > 3 {
		return nil, newRPCErr(CodeInvalidParams, "expected offset, num, and optional keys parameters")
	}
	offset, rpcErr := decodeIntParam(params[0], "offset")
	if rpcErr != nil {
		return nil, rpcErr
	}
	num, rpcErr := decodeIntParam(params[1], "num")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if num < 0 {
		return nil, newRPCErr(CodeInvalidParams, "num must be non-negative")
	}
	keys, rpcErr := decodeOptionalKeysParam(params, 2)
	if rpcErr != nil {
		return nil, rpcErr
	}
	tasks, err := fetch(ctx, offset, num)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return s.mapTaskSliceStatus(tasks, keys)
}

func (s *Server) rpcTellStatus(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 2 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.tellStatus expects 1 or 2 parameters")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	keys, rpcErr := decodeOptionalKeysParam(params, 1)
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := s.backend.GetTask(ctx, gid)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	statusObj, err := mapTaskStatusWithExtraTrackers(t, keys, s.lookupActiveBTTrackers(t, keys))
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return statusObj, nil
}

func (s *Server) rpcGetGlobalStat(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getGlobalStat takes no parameters")
	}
	stat, err := s.backend.GlobalStat(ctx)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapGlobalStat(stat), nil
}

func (s *Server) rpcTaskControl(
	ctx context.Context,
	params []jsontext.Value,
	op func(ctx context.Context, gid task.GID) error,
) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "expected exactly 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	if err := op(ctx, gid); err != nil {
		return nil, engineRPCErr(err)
	}
	return gid.String(), nil
}

func (s *Server) rpcTaskRemove(
	ctx context.Context,
	params []jsontext.Value,
	method string,
	op func(ctx context.Context, gid task.GID) error,
) (any, *rpcError) {
	gid, rpcErr := decodeRemoveGIDParams(params, method)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if err := op(ctx, gid); err != nil {
		return nil, engineRPCErr(err)
	}
	return gid.String(), nil
}

func (s *Server) rpcRemoveDownloadResult(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	gid, rpcErr := decodeRemoveGIDParams(params, "aria2.removeDownloadResult")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if err := s.backend.RemoveDownloadResult(ctx, gid); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

// decodeRemoveGIDParams tolerates an ignored trailing bool/null (e.g. Chrome Aria2 Explorer's removeFile arg) to match aria2c without deleting local files over RPC.
func decodeRemoveGIDParams(params []jsontext.Value, method string) (task.GID, *rpcError) {
	var zero task.GID
	if len(params) < 1 || len(params) > 2 {
		return zero, newRPCErr(CodeInvalidParams, method+" expects 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return zero, rpcErr
	}
	if len(params) == 2 {
		switch params[1].Kind() {
		case 't', 'f', 'n':
		default:
			return zero, newRPCErr(CodeInvalidParams, method+" optional second parameter must be a boolean or null")
		}
	}
	return gid, nil
}

func (s *Server) rpcPurgeDownloadResult(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.purgeDownloadResult takes no parameters")
	}
	if _, err := s.backend.PurgeDownloadResult(ctx); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

func (s *Server) rpcGetVersion(params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getVersion takes no parameters")
	}
	return VersionDTO{
		Version:         s.buildVersion,
		EnabledFeatures: s.enabledFeatures(),
	}, nil
}

func (s *Server) enabledFeatures() []string {
	features := make([]string, 0, 7)
	features = append(features, "Async DNS", "HTTPS", "Message Digest", "Metalink")
	protos := s.backend.EnabledProtocols()
	if slices.Contains(protos, task.ProtocolBitTorrent) {
		features = append(features, "BitTorrent")
	}
	if !s.runtimeConfig().disableIPv6 {
		features = append(features, "IPv6")
	}
	if slices.Contains(protos, task.ProtocolSFTP) {
		features = append(features, "SFTP")
	}
	slices.Sort(features)
	return features
}

func (s *Server) rpcGetGlobalOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getGlobalOption takes no parameters")
	}
	snap, err := s.backend.GetEffectiveGlobalOptions(ctx)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	out := MapGlobalOptionsSnapshotToAria2(snap)
	s.applyGlobalRuntimeOptions(out)
	return out, nil
}

func (s *Server) rpcGetOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getOption expects 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	eff, err := s.backend.GetTaskOption(ctx, gid)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return s.stripTaskRuntimeOptions(MapEffectiveTaskOptionsToAria2(eff)), nil
}

func (s *Server) rpcGetFiles(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getFiles expects 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := s.backend.GetTask(ctx, gid)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapTaskFiles(t), nil
}

func (s *Server) rpcGetUris(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getUris expects 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	t, err := s.backend.GetTask(ctx, gid)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapTaskURIs(t.URIs, t.State), nil
}

func (s *Server) rpcGetPeers(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getPeers expects 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	peers, err := s.backend.GetPeers(ctx, gid)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapPeers(peers), nil
}

func (s *Server) rpcGetServers(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getServers expects 1 gid parameter")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	servers, err := s.backend.GetServers(ctx, gid)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapFileServers(servers), nil
}

func (s *Server) rpcChangeURI(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 4 || len(params) > 5 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changeUri expects 4 or 5 parameters")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	fileIndex, rpcErr := decodeIntParam(params[1], "fileIndex")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if fileIndex < 1 {
		return nil, newRPCErr(CodeInvalidParams, "fileIndex must be >= 1")
	}
	delURIs, rpcErr := decodeStringSliceParam(params[2], "delUris")
	if rpcErr != nil {
		return nil, rpcErr
	}
	addURIs, rpcErr := decodeStringSliceParam(params[3], "addUris")
	if rpcErr != nil {
		return nil, rpcErr
	}
	posOpt, rpcErr := decodeOptionalPositionParam(params, 4)
	if rpcErr != nil {
		return nil, rpcErr
	}
	deleted, added, err := s.backend.ChangeURI(ctx, gid, fileIndex, delURIs, addURIs, posOpt)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return [2]int{deleted, added}, nil
}

func (s *Server) rpcGlobalControl(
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

func (s *Server) rpcShutdown(params []jsontext.Value, hooks *postWriteHooks, force bool) (any, *rpcError) {
	if len(params) != 0 {
		method := "aria2.shutdown"
		if force {
			method = "aria2.forceShutdown"
		}
		return nil, newRPCErr(CodeInvalidParams, method+" takes no parameters")
	}
	s.scheduleShutdownCallback(hooks, force)
	return "OK", nil
}

func (s *Server) rpcChangeOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 2 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changeOption expects gid and options parameters")
	}
	gid, rpcErr := decodeGIDParam(params[0])
	if rpcErr != nil {
		return nil, rpcErr
	}
	rawOpts, rpcErr := decodeObjectParam(params[1], "options")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if rpcErr := s.rejectTaskRuntimeOptions(rawOpts); rpcErr != nil {
		return nil, rpcErr
	}
	layer, err := MapAria2ToTaskOptionLayer(rawOpts)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	if err := s.backend.ChangeTaskOption(ctx, gid, layer); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

func (s *Server) rpcChangeGlobalOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changeGlobalOption expects 1 options parameter")
	}
	rawOpts, rpcErr := decodeObjectParam(params[0], "options")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if s.runtimeOptions != nil {
		return s.changeGlobalOptionWithRuntime(ctx, rawOpts)
	}
	layer, err := MapAria2ToGlobalOptionLayer(rawOpts)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	if err := s.backend.ChangeGlobalOption(ctx, layer); err != nil {
		return nil, engineRPCErr(err)
	}
	return "OK", nil
}

func (s *Server) rpcChangePosition(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 3 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changePosition expects gid, pos, and how parameters")
	}
	gid, rpcErr := decodeGIDParam(params[0])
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
	how, rpcErr := parsePositionHow(howRaw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	newPos, err := s.backend.ChangePosition(ctx, gid, pos, how)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return newPos, nil
}

func parsePositionHow(raw string) (engine.PositionHow, *rpcError) {
	switch raw {
	case "POS_SET":
		return engine.PositionSet, nil
	case "POS_CUR":
		return engine.PositionCur, nil
	case "POS_END":
		return engine.PositionEnd, nil
	default:
		return engine.PositionHowInvalid, newRPCErr(CodeInvalidParams, "how must be POS_SET, POS_CUR, or POS_END")
	}
}

func (s *Server) mapTaskSliceStatus(tasks []*task.Task, keys []string) ([]map[string]any, *rpcError) {
	out := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		m, err := mapTaskStatusWithExtraTrackers(t, keys, s.lookupActiveBTTrackers(t, keys))
		if err != nil {
			return nil, engineRPCErr(err)
		}
		out = append(out, m)
	}
	return out, nil
}

func decodeGIDParam(raw jsontext.Value) (task.GID, *rpcError) {
	var zero task.GID
	s, rpcErr := decodeStringParam(raw, "gid")
	if rpcErr != nil {
		return zero, rpcErr
	}
	gid, err := task.ParseGID(s)
	if err != nil {
		return zero, engineRPCErr(fmt.Errorf("%w: %w", engine.ErrInvalidGID, err))
	}
	return gid, nil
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
