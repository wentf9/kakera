package aria2rpc

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

const (
	jsonRPCVersion  = "2.0"
	maxBatchEntries = 1024
)

type rpcRequestEnvelope struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params"`
}

type rpcSuccessResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result"`
}

type rpcErrorResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Error   rpcError       `json:"error"`
}

func nullJSONID() jsontext.Value {
	return jsontext.Value("null")
}

type rpcCallContext struct {
	hooks         *postWriteHooks
	onAuthSuccess func()
	outerAuthed   bool
	inMulticall   bool
}

type rpcPayloadResult struct {
	body          []byte
	hooks         *postWriteHooks
	isSingleError bool
}

func (h *Handler) handlePayload(ctx context.Context, payload []byte) []byte {
	res := h.handlePayloadWithHooks(ctx, payload, nil)
	h.firePostWriteHooks(res.hooks)
	return res.body
}

func (h *Handler) handlePayloadWithHooks(ctx context.Context, payload []byte, onAuthSuccess func()) rpcPayloadResult {
	hooks := &postWriteHooks{}
	call := rpcCallContext{
		hooks:         hooks,
		onAuthSuccess: onAuthSuccess,
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return rpcPayloadResult{
			body: marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(CodeParseError, "Parse error"),
			}),
			hooks:         hooks,
			isSingleError: true,
		}
	}
	switch trimmed[0] {
	case '[':
		return h.handleBatchPayload(ctx, trimmed, call)
	case '{':
		return h.handleSinglePayload(ctx, trimmed, call)
	default:
		code, msg := CodeParseError, "Parse error"
		if jsontext.Value(trimmed).IsValid() {
			code, msg = CodeInvalidRequest, "Invalid Request"
		}
		return rpcPayloadResult{
			body: marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(code, msg),
			}),
			hooks:         hooks,
			isSingleError: true,
		}
	}
}

func (h *Handler) handleBatchPayload(ctx context.Context, trimmed []byte, call rpcCallContext) rpcPayloadResult {
	var rawItems []jsontext.Value
	if err := jsonv2.Unmarshal(trimmed, &rawItems); err != nil {
		return rpcPayloadResult{
			body: marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(CodeParseError, "Parse error"),
			}),
			hooks:         call.hooks,
			isSingleError: true,
		}
	}
	if len(rawItems) == 0 {
		return rpcPayloadResult{
			body: marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(CodeInvalidRequest, "Invalid Request"),
			}),
			hooks:         call.hooks,
			isSingleError: true,
		}
	}
	if len(rawItems) > maxBatchEntries {
		return rpcPayloadResult{
			body: marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(CodeInvalidRequest, "batch size exceeds limit"),
			}),
			hooks:         call.hooks,
			isSingleError: true,
		}
	}
	responses := make([]any, 0, len(rawItems))
	for _, rawItem := range rawItems {
		if respObj := h.executeSingleRaw(ctx, rawItem, call); respObj != nil {
			responses = append(responses, respObj)
		}
	}
	if len(responses) == 0 {
		return rpcPayloadResult{hooks: call.hooks}
	}
	return rpcPayloadResult{
		body:  marshalRPCPayload(responses),
		hooks: call.hooks,
	}
}

func (h *Handler) handleSinglePayload(ctx context.Context, trimmed []byte, call rpcCallContext) rpcPayloadResult {
	if !jsontext.Value(trimmed).IsValid() {
		return rpcPayloadResult{
			body: marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(CodeParseError, "Parse error"),
			}),
			hooks:         call.hooks,
			isSingleError: true,
		}
	}
	respObj := h.executeSingleRaw(ctx, jsontext.Value(trimmed), call)
	if respObj == nil {
		return rpcPayloadResult{hooks: call.hooks}
	}
	_, isErr := respObj.(rpcErrorResponse)
	return rpcPayloadResult{
		body:          marshalRPCPayload(respObj),
		hooks:         call.hooks,
		isSingleError: isErr,
	}
}

func (h *Handler) executeSingleRaw(ctx context.Context, raw jsontext.Value, call rpcCallContext) any {
	if raw.Kind() != '{' {
		return rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      nullJSONID(),
			Error:   *newRPCErr(CodeInvalidRequest, "Invalid Request"),
		}
	}
	var env rpcRequestEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		return rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      nullJSONID(),
			Error:   *newRPCErr(CodeInvalidRequest, "Invalid Request"),
		}
	}
	id, isNotification, idValid := parseRequestID(env.ID)
	if !idValid {
		return rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      nullJSONID(),
			Error:   *newRPCErr(CodeInvalidRequest, "Invalid Request"),
		}
	}
	if env.JSONRPC != jsonRPCVersion || env.Method == "" {
		return rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      responseIDOrNull(id, isNotification),
			Error:   *newRPCErr(CodeInvalidRequest, "Invalid Request"),
		}
	}
	params, paramErr := parseParamsArray(env.Params)
	if paramErr != nil {
		if isNotification {
			return nil
		}
		return rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Error:   *paramErr,
		}
	}
	result, rpcErr := h.dispatchMethod(ctx, env.Method, params, call)
	if isNotification {
		return nil
	}
	if rpcErr != nil {
		return rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Error:   *rpcErr,
		}
	}
	return rpcSuccessResponse{
		JSONRPC: jsonRPCVersion,
		ID:      id,
		Result:  result,
	}
}

func parseRequestID(raw jsontext.Value) (id jsontext.Value, isNotification, ok bool) {
	if len(raw) == 0 {
		return nil, true, true
	}
	switch raw.Kind() {
	case '"', '0', 'n':
		return raw.Clone(), false, true
	default:
		return nil, false, false
	}
}

func responseIDOrNull(id jsontext.Value, isNotification bool) jsontext.Value {
	if isNotification || len(id) == 0 {
		return nullJSONID()
	}
	return id
}

func parseParamsArray(raw jsontext.Value) ([]jsontext.Value, *rpcError) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return nil, nil
	}
	if raw.Kind() != '[' {
		return nil, newRPCErr(CodeInvalidParams, "params must be an array")
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(raw, &items); err != nil {
		return nil, newRPCErr(CodeInvalidParams, "invalid params array")
	}
	return items, nil
}

func marshalRPCPayload(v any) []byte {
	out, err := jsonv2.Marshal(v)
	if err != nil {
		fallback, _ := jsonv2.Marshal(rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      nullJSONID(),
			Error:   rpcError{Code: CodeInternalError, Message: "Internal error"},
		})
		return fallback
	}
	return out
}
