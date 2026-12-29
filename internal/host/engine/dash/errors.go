package dash

import (
	"context"
	"errors"
	"io/fs"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	// ErrInvalidConfig 表示 DASH 引擎配置不合法。
	ErrInvalidConfig = errors.New("dash: invalid engine config")
	// ErrInvalidEngine 表示 DASH 引擎未初始化。
	ErrInvalidEngine = errors.New("dash: uninitialized engine")
	// ErrEngineClosed 表示 DASH 引擎已关闭。
	ErrEngineClosed = errors.New("dash: engine closed")
	// ErrEngineDisabled 表示 DASH 引擎当前处于禁用状态。
	ErrEngineDisabled = errors.New("dash: engine disabled")
	// ErrInvalidSession 表示 DASH 会话未初始化。
	ErrInvalidSession = errors.New("dash: uninitialized session")
	// ErrUnsupportedURI 表示 URI 不符合 DASH 路由规则。
	ErrUnsupportedURI = errors.New("dash: unsupported URI")
	// ErrInvalidMPD 表示 MPD XML 文档格式错误、违反安全约束或缺少必要元数据。
	ErrInvalidMPD = errors.New("dash: invalid MPD manifest")
	// ErrDynamicMPDUnsupported 表示暂不支持动态直播（type="dynamic"）MPD 清单。
	ErrDynamicMPDUnsupported = errors.New("dash: dynamic MPD manifest is not supported")
	// ErrUnsupportedDRM 表示所选轨道包含 DRM（ContentProtection）保护，按 fail-closed 拒绝下载。
	ErrUnsupportedDRM = errors.New("dash: DRM-protected stream is not supported")
	// ErrManifestTooLarge 表示 MPD 清单超出最大允许体积。
	ErrManifestTooLarge = errors.New("dash: manifest exceeds maximum allowed size")
	// ErrTooManySegments 表示展开后的分段数量超出最大允许上限。
	ErrTooManySegments = errors.New("dash: manifest exceeds maximum allowed segment count")
	// ErrSegmentTooLarge 表示单个分段体积超出最大允许上限。
	ErrSegmentTooLarge = errors.New("dash: segment exceeds maximum allowed size")
	// ErrInvalidTrackMode 表示轨道选择模式枚举值非法。
	ErrInvalidTrackMode = errors.New("dash: invalid track selection mode")
)

func errorKindForDASH(err error) task.ErrorKind {
	if err == nil {
		return task.ErrorUnknown
	}
	if re, ok := errors.AsType[*ports.RemoteError](err); ok {
		if kind := errorKindForHTTPStatus(re.HTTPStatus); kind.IsError() {
			return kind
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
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
	case isManifestOrOptionError(err):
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

func isManifestOrOptionError(err error) bool {
	return errors.Is(err, ports.ErrInvalidArgument) ||
		errors.Is(err, ports.ErrFlavorMismatch) ||
		errors.Is(err, ErrInvalidConfig) ||
		errors.Is(err, ErrEngineDisabled) ||
		errors.Is(err, ErrUnsupportedURI) ||
		errors.Is(err, ErrInvalidMPD) ||
		errors.Is(err, ErrDynamicMPDUnsupported) ||
		errors.Is(err, ErrUnsupportedDRM) ||
		errors.Is(err, ErrManifestTooLarge) ||
		errors.Is(err, ErrTooManySegments) ||
		errors.Is(err, ErrSegmentTooLarge) ||
		errors.Is(err, ErrInvalidTrackMode) ||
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
