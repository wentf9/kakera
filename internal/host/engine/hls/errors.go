package hls

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	// ErrInvalidConfig 表示 HLS 引擎初始化配置不合法。
	ErrInvalidConfig = errors.New("hls: invalid engine config")
	// ErrInvalidEngine 表示使用了未初始化的 HLS 引擎零值实例。
	ErrInvalidEngine = errors.New("hls: uninitialized engine")
	// ErrEngineClosed 表示 HLS 引擎已关闭。
	ErrEngineClosed = errors.New("hls: engine closed")
	// ErrInvalidSession 表示使用了未初始化的 HLS 会话零值实例。
	ErrInvalidSession = errors.New("hls: uninitialized session")
	// ErrUnsupportedURI 表示 URI 不属于 HLS 支持的协议或路径格式。
	ErrUnsupportedURI = errors.New("hls: unsupported URI")
	// ErrInvalidPlaylist 表示 M3U8 播放列表语法或语义非法。
	ErrInvalidPlaylist = errors.New("hls: invalid M3U8 playlist")
	// ErrPlaylistTooLarge 表示播放列表体积超过配置上限。
	ErrPlaylistTooLarge = errors.New("hls: playlist exceeds maximum allowed size")
	// ErrTooManySegments 表示播放列表分片或变体数量超过配置上限。
	ErrTooManySegments = errors.New("hls: playlist exceeds maximum allowed segment count")
	// ErrUnsupportedEncryption 表示遇到了不受支持的加密方式或 KEYFORMAT。
	ErrUnsupportedEncryption = errors.New("hls: unsupported encryption method")
	// ErrInvalidKey 表示 AES-128 密钥响应长度或来源非法。
	ErrInvalidKey = errors.New("hls: invalid AES-128 key")
	// ErrDecryptFailed 表示 AES-128-CBC 解密或 PKCS#7 去填充失败。
	ErrDecryptFailed = errors.New("hls: AES-128-CBC decryption failed")
	// ErrSegmentTooLarge 表示单个分片大小超过配置上限。
	ErrSegmentTooLarge = errors.New("hls: segment exceeds maximum allowed size")
	// ErrInvalidStreamingPolicy 表示流媒体轨道选择或直播策略参数非法。
	ErrInvalidStreamingPolicy = errors.New("hls: invalid streaming policy")
	// ErrNotLiveSession 表示对非直播会话调用了直播专属操作（如 FinishRecording）。
	ErrNotLiveSession = errors.New("hls: session is not a live recording")
	// ErrLiveStallTimeout 表示直播流停更超时且未录得可交付数据。
	ErrLiveStallTimeout = errors.New("hls: live stream stalled before receiving data")
)

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func wrapRedactedErr(sentinel error, contextMsg string, err error) error {
	if err == nil {
		return fmt.Errorf("%w: %s", sentinel, redact.Text(contextMsg))
	}
	msg := fmt.Sprintf("%s: %s: %s", sentinel.Error(), redact.Text(contextMsg), redact.Error(err))
	return &redactedError{
		msg:   msg,
		cause: sentinel,
	}
}

func errorKindForHLS(err error) task.ErrorKind {
	if err == nil {
		return task.ErrorUnknown
	}
	if re, ok := errors.AsType[*ports.RemoteError](err); ok {
		if kind := errorKindForHTTPStatus(re.HTTPStatus); kind.IsError() {
			return kind
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrLiveStallTimeout):
		return task.ErrorTimeout
	case errors.Is(err, ports.ErrInsufficientSpace):
		return task.ErrorInsufficientSpace
	case errors.Is(err, ports.ErrLinkExpired):
		return task.ErrorAuthFailed
	case errors.Is(err, ports.ErrSourceChanged):
		return task.ErrorSourceChanged
	case errors.Is(err, ports.ErrUnsupportedRange):
		return task.ErrorProtocol
	case errors.Is(err, ports.ErrFatalRemote):
		return task.ErrorNotFound
	case errors.Is(err, ports.ErrTransientRemote), errors.Is(err, ports.ErrFetcherClosed):
		return task.ErrorNetwork
	case errors.Is(err, ports.ErrPathEscape),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission),
		errors.Is(err, ports.ErrAlreadyExists),
		errors.Is(err, ports.ErrSinkClosed):
		return task.ErrorDiskIO
	case isPlaylistOrOptionError(err):
		return task.ErrorInvalidInput
	default:
		return task.ErrorUnknown
	}
}

func errorKindForHTTPStatus(status int) task.ErrorKind {
	switch {
	case status == 404:
		return task.ErrorNotFound
	case status == 401 || status == 403 || status == 410:
		return task.ErrorAuthFailed
	case status == 408:
		return task.ErrorTimeout
	case status == 412:
		return task.ErrorSourceChanged
	case status == 416:
		return task.ErrorProtocol
	case status == 429 || (status >= 500 && status <= 599):
		return task.ErrorNetwork
	case status >= 400 && status <= 499:
		return task.ErrorRemoteFatal
	case status >= 100 && status <= 599:
		return task.ErrorProtocol
	default:
		return task.ErrorNone
	}
}

func isPlaylistOrOptionError(err error) bool {
	return errors.Is(err, ports.ErrInvalidArgument) ||
		errors.Is(err, ports.ErrFlavorMismatch) ||
		errors.Is(err, ErrInvalidConfig) ||
		errors.Is(err, ErrInvalidStreamingPolicy) ||
		errors.Is(err, ErrUnsupportedURI) ||
		errors.Is(err, ErrInvalidPlaylist) ||
		errors.Is(err, ErrPlaylistTooLarge) ||
		errors.Is(err, ErrTooManySegments) ||
		errors.Is(err, ErrUnsupportedEncryption) ||
		errors.Is(err, ErrInvalidKey) ||
		errors.Is(err, ErrDecryptFailed) ||
		errors.Is(err, ErrSegmentTooLarge) ||
		isPathAlgError(err)
}

func isPathAlgError(err error) bool {
	return errors.Is(err, pathalg.ErrInvalidFlavor) ||
		errors.Is(err, pathalg.ErrEmptyPath) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrNotAbsolute) ||
		errors.Is(err, pathalg.ErrInvalidDir) ||
		errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrInvalidComponent) ||
		errors.Is(err, pathalg.ErrReservedName) ||
		errors.Is(err, pathalg.ErrComponentTooLong) ||
		errors.Is(err, pathalg.ErrInvalidSuffix)
}
