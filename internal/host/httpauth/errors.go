package httpauth

import "errors"

var (
	// ErrInvalidStore 表示访问了未初始化或无效的 CookieStore / NetrcStore。
	ErrInvalidStore = errors.New("httpauth: invalid store")
	// ErrInvalidCookieData 表示 Cookie 输入内容格式非法、包含受禁字符或违反安全约束。
	ErrInvalidCookieData = errors.New("httpauth: invalid cookie data")
	// ErrCookieDataTooLarge 表示 Cookie 原始输入体积超过 MaxCookieFileBytes 上限。
	ErrCookieDataTooLarge = errors.New("httpauth: cookie data exceeds size limit")
	// ErrTooManyCookies 表示 Cookie 条目数超过 MaxCookieEntries 上限。
	ErrTooManyCookies = errors.New("httpauth: cookie entry count exceeds limit")
	// ErrInvalidImportMode 表示未受支持的运行时 Cookie 导入模式。
	ErrInvalidImportMode = errors.New("httpauth: invalid cookie import mode")
	// ErrInvalidNetrcData 表示 .netrc 输入内容词法非法、包含受禁字符或违反安全约束。
	ErrInvalidNetrcData = errors.New("httpauth: invalid netrc data")
	// ErrNetrcDataTooLarge 表示 .netrc 原始输入体积超过 MaxNetrcFileBytes 上限。
	ErrNetrcDataTooLarge = errors.New("httpauth: netrc data exceeds size limit")
	// ErrTooManyNetrcEntries 表示 .netrc 条目数超过 MaxNetrcEntries 上限。
	ErrTooManyNetrcEntries = errors.New("httpauth: netrc entry count exceeds limit")
)
