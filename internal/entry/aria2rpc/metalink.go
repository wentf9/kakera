package aria2rpc

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

// rpcAddMetalink 实现 Aria2 JSON-RPC 2.0 的 aria2.addMetalink([secret,] metalink[, options[, position]])。
// 解析并校验 base64 编码的 Metalink（v4/v3）文档后，委托核心引擎拆分建单并返回 GID 字符串数组。
func (h *Handler) rpcAddMetalink(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) < 1 || len(params) > 3 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.addMetalink expects 1 to 3 parameters")
	}
	metaBlob, rpcErr := h.decodeBase64PayloadParam(params[0], "metalink")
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
	tasks, err := h.backend.AddMetalink(ctx, engine.AddMetalinkRequest{
		MetaBlob: metaBlob,
		Options:  opts,
		Position: posOpt,
		Paused:   paused,
	})
	if err != nil {
		return nil, engineRPCErr(err)
	}
	gids := make([]string, len(tasks))
	for i, t := range tasks {
		gids[i] = t.ID.String()
	}
	return gids, nil
}

// decodeBase64PayloadParam 解码并校验 torrent / metalink 等受 maxBodyBytes 约束的 base64 载荷参数。
func (h *Handler) decodeBase64PayloadParam(raw jsontext.Value, field string) ([]byte, *rpcError) {
	b64, rpcErr := decodeStringParam(raw, field)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if strings.ContainsAny(b64, "\r\n") {
		b64 = strings.NewReplacer("\r", "", "\n", "").Replace(b64)
	}
	if b64 == "" {
		return nil, newRPCErr(CodeInvalidParams, field+" must not be empty")
	}
	if h.maxBodyBytes > 0 && int64(base64.StdEncoding.DecodedLen(len(b64)))-2 > h.maxBodyBytes {
		return nil, newRPCErr(CodeInvalidParams, field+" exceeds maximum size")
	}
	metaBlob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(metaBlob) == 0 {
		return nil, newRPCErr(CodeInvalidParams, field+" must be valid base64")
	}
	if h.maxBodyBytes > 0 && int64(len(metaBlob)) > h.maxBodyBytes {
		return nil, newRPCErr(CodeInvalidParams, field+" exceeds maximum size")
	}
	return metaBlob, nil
}
