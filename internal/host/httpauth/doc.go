// Package httpauth 提供纯内存的 HTTP 认证底座，包括：
//   - Netscape cookies.txt（含 #HttpOnly_ 前缀）与 JSON Cookie 自动识别解析器；
//   - 双层只读 CookieStore（文件层 + 内存运行时层），严格遵循 RFC 6265 匹配与安全边界；
//   - 标准 .netrc 词法解析器与线程安全 NetrcStore。
//
// 本包严禁直接访问操作系统文件系统或网络栈，所有敏感凭证均封装在 secret.Box 中。
package httpauth
