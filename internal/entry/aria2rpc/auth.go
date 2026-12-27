package aria2rpc

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strings"
)

const tokenParamPrefix = "token:"

func (h *Handler) verifySecretCandidate(candidate string) error {
	authReq, creds := h.currentCreds()
	if !authReq {
		return nil
	}
	if !creds.AuthRequired() || !creds.VerifySecret(candidate) {
		return ErrUnauthorized
	}
	return nil
}

func extractTokenParam(raw jsontext.Value) (candidate string, isToken bool, err error) {
	if raw.Kind() != '"' {
		return "", false, nil
	}
	var str string
	if err := jsonv2.Unmarshal(raw, &str); err != nil {
		return "", false, err
	}
	after, ok := strings.CutPrefix(str, tokenParamPrefix)
	if !ok {
		return "", false, nil
	}
	return after, true, nil
}

type aria2AuthResult struct {
	params       []jsontext.Value
	callerAuthed bool
}

func (h *Handler) authorizeAria2Call(params []jsontext.Value, call rpcCallContext) (aria2AuthResult, *rpcError) {
	if len(params) > 0 {
		cand, isToken, err := extractTokenParam(params[0])
		if err != nil {
			if authReq, _ := h.currentCreds(); !authReq {
				return aria2AuthResult{params: params}, nil
			}
			return aria2AuthResult{}, unauthorizedRPCErr()
		}
		if isToken {
			authReq, matched := h.verifySecretWithHook(cand, call.onAuthSuccess)
			if !authReq {
				return aria2AuthResult{params: params[1:]}, nil
			}
			if !matched {
				return aria2AuthResult{}, unauthorizedRPCErr()
			}
			return aria2AuthResult{params: params[1:], callerAuthed: true}, nil
		}
	}
	authReq, creds := h.currentCreds()
	if !authReq {
		return aria2AuthResult{params: params}, nil
	}
	if !creds.AuthRequired() {
		return aria2AuthResult{}, unauthorizedRPCErr()
	}
	if call.outerAuthed {
		return aria2AuthResult{params: params, callerAuthed: true}, nil
	}
	return aria2AuthResult{}, unauthorizedRPCErr()
}

func unauthorizedRPCErr() *rpcError {
	return &rpcError{Code: CodeAria2Unauthorized, Message: "Unauthorized"}
}
