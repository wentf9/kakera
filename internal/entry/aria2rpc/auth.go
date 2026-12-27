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

func (h *Handler) authorizeAria2Call(params []jsontext.Value, call rpcCallContext) ([]jsontext.Value, bool, *rpcError) {
	if len(params) > 0 {
		cand, isToken, err := extractTokenParam(params[0])
		if err != nil {
			if authReq, _ := h.currentCreds(); !authReq {
				return params, false, nil
			}
			return nil, false, unauthorizedRPCErr()
		}
		if isToken {
			authReq, matched := h.verifySecretWithHook(cand, call.onAuthSuccess)
			if !authReq {
				return params[1:], false, nil
			}
			if !matched {
				return nil, false, unauthorizedRPCErr()
			}
			return params[1:], true, nil
		}
	}
	authReq, creds := h.currentCreds()
	if !authReq {
		return params, false, nil
	}
	if !creds.AuthRequired() {
		return nil, false, unauthorizedRPCErr()
	}
	if call.outerAuthed {
		return params, true, nil
	}
	return nil, false, unauthorizedRPCErr()
}

func unauthorizedRPCErr() *rpcError {
	return &rpcError{Code: CodeAria2Unauthorized, Message: "Unauthorized"}
}
