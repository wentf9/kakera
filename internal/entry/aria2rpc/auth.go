package aria2rpc

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strings"
)

const tokenParamPrefix = "token:"

func (s *Server) verifySecretCandidate(candidate string) error {
	_, box := s.currentSecret()
	if !box.EqualString(candidate) {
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

func (s *Server) authorizeAria2Call(params []jsontext.Value, call rpcCallContext) ([]jsontext.Value, *rpcError) {
	if len(params) > 0 {
		cand, isToken, err := extractTokenParam(params[0])
		if err != nil {
			if hasSecret, _ := s.currentSecret(); !hasSecret {
				return params, nil
			}
			return nil, unauthorizedRPCErr()
		}
		if isToken {
			hasSecret, matched := s.verifySecretWithHook(cand, call.onAuthSuccess)
			if !hasSecret {
				return params, nil
			}
			if !matched {
				return nil, unauthorizedRPCErr()
			}
			return params[1:], nil
		}
	}
	if hasSecret, _ := s.currentSecret(); !hasSecret {
		return params, nil
	}
	if call.outerAuthed {
		return params, nil
	}
	return nil, unauthorizedRPCErr()
}

func unauthorizedRPCErr() *rpcError {
	return &rpcError{Code: CodeAria2Unauthorized, Message: "Unauthorized"}
}
