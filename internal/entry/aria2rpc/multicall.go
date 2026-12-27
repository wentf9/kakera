package aria2rpc

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

const maxMulticallEntries = 1024

type multicallEntry struct {
	MethodName string         `json:"methodName"`
	Params     jsontext.Value `json:"params"`
}

type multicallOuter struct {
	callsRaw    jsontext.Value
	outerAuthed bool
}

func (h *Handler) handleSystemMulticall(ctx context.Context, params []jsontext.Value, call rpcCallContext) (any, *rpcError) {
	if call.inMulticall {
		return nil, newRPCErr(CodeInvalidRequest, "nested system.multicall is not allowed")
	}
	outer, rpcErr := h.parseMulticallOuterParams(params, call.onAuthSuccess)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if outer.callsRaw.Kind() != '[' {
		return nil, newRPCErr(CodeInvalidParams, "system.multicall requires an array of call descriptors")
	}
	var rawCalls []jsontext.Value
	if err := jsonv2.Unmarshal(outer.callsRaw, &rawCalls); err != nil {
		return nil, newRPCErr(CodeInvalidParams, "invalid system.multicall call array")
	}
	if len(rawCalls) > maxMulticallEntries {
		return nil, newRPCErr(CodeInvalidParams, "system.multicall call count exceeds limit")
	}
	innerCall := rpcCallContext{
		hooks:         call.hooks,
		onAuthSuccess: call.onAuthSuccess,
		outerAuthed:   outer.outerAuthed,
		inMulticall:   true,
	}
	results := make([]any, len(rawCalls))
	for i, rawCall := range rawCalls {
		results[i] = h.executeMulticallEntry(ctx, rawCall, innerCall)
	}
	return results, nil
}

func (h *Handler) parseMulticallOuterParams(params []jsontext.Value, onAuthSuccess func()) (multicallOuter, *rpcError) {
	switch len(params) {
	case 1:
		return multicallOuter{callsRaw: params[0]}, nil
	case 2:
		cand, isToken, err := extractTokenParam(params[0])
		if err != nil {
			return multicallOuter{}, newRPCErr(CodeInvalidParams, "invalid token parameter")
		}
		if !isToken {
			return multicallOuter{}, newRPCErr(CodeInvalidParams, "expected leading token parameter")
		}
		if authReq, matched := h.verifySecretWithHook(cand, onAuthSuccess); authReq {
			if !matched {
				return multicallOuter{}, unauthorizedRPCErr()
			}
			return multicallOuter{callsRaw: params[1], outerAuthed: true}, nil
		}
		return multicallOuter{callsRaw: params[1]}, nil
	default:
		return multicallOuter{}, newRPCErr(CodeInvalidParams, "system.multicall expects 1 or 2 parameters")
	}
}

func (h *Handler) executeMulticallEntry(ctx context.Context, rawCall jsontext.Value, call rpcCallContext) any {
	if rawCall.Kind() != '{' {
		return rpcError{Code: CodeInvalidRequest, Message: "Invalid Request"}
	}
	var entry multicallEntry
	if err := jsonv2.Unmarshal(rawCall, &entry); err != nil || entry.MethodName == "" {
		return rpcError{Code: CodeInvalidRequest, Message: "Invalid Request"}
	}
	entryParams, paramErr := parseParamsArray(entry.Params)
	if paramErr != nil {
		return *paramErr
	}
	res, callErr := h.dispatchMethod(ctx, entry.MethodName, entryParams, call)
	if callErr != nil {
		return *callErr
	}
	return []any{res}
}

func (h *Handler) handleSystemListMethods(params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "system.listMethods takes no parameters")
	}
	return []string{
		"aria2.addMetalink",
		"aria2.addTorrent",
		"aria2.addUri",
		"aria2.changeGlobalOption",
		"aria2.changeOption",
		"aria2.changePosition",
		"aria2.changeUri",
		"aria2.forcePause",
		"aria2.forcePauseAll",
		"aria2.forceRemove",
		"aria2.forceShutdown",
		"aria2.getFiles",
		"aria2.getGlobalOption",
		"aria2.getGlobalStat",
		"aria2.getOption",
		"aria2.getPeers",
		"aria2.getServers",
		"aria2.getUris",
		"aria2.getVersion",
		"aria2.pause",
		"aria2.pauseAll",
		"aria2.purgeDownloadResult",
		"aria2.remove",
		"aria2.removeDownloadResult",
		"aria2.shutdown",
		"aria2.tellActive",
		"aria2.tellStatus",
		"aria2.tellStopped",
		"aria2.tellWaiting",
		"aria2.unpause",
		"aria2.unpauseAll",
		"system.listMethods",
		"system.listNotifications",
		"system.multicall",
	}, nil
}

func (h *Handler) handleSystemListNotifications(params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "system.listNotifications takes no parameters")
	}
	return []string{
		notifyBtDownloadComplete,
		notifyDownloadComplete,
		notifyDownloadError,
		notifyDownloadPause,
		notifyDownloadStart,
		notifyDownloadStop,
	}, nil
}
