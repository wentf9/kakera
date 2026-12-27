// Package docattachclean 测试合规指令附着与文档注释零误报。
package docattachclean

import "sync"

const A = 1

//kakera:opaque
//kakera:failclosed
type CleanOpaque struct {
	id int
	//kakera:secretuse
	cache string
	raw   int //kakera:borrowed
}

// CleanMixed explains an external constraint before directives.
//
//kakera:opaque
//kakera:failclosed
type CleanMixed struct {
	x int
}

//kakera:dto
type CleanDTO struct {
	Name string
}

//kakera:opaque
type (
	SingleGrouped struct{}
)

type (
	//kakera:opaque
	GroupedOne struct{}
	//kakera:opaque
	GroupedTwo struct{}
)

type CleanIface interface {
	//kakera:syncclosure
	//kakera:borrowed
	WithHandle(fn func(x int))
}

//kakera:syncclosure
//kakera:borrowed
//kakera:secretuse
func CleanParams(
	//kakera:borrowed
	a int,
	b int, //kakera:borrowed
	/* //kakera:borrowed */ c int,
	d int, /* //kakera:borrowed */
) {
	_, _, _, _ = a, b, c, d
}

//kakera:buildvar
var buildVersion = "dev"

var (
	//kakera:buildvar
	buildCommit = "none"
)

// CleanMethod matches its own method name.
func (c *CleanOpaque) CleanMethod() {}

// CleanOpaque.QualifiedMethod matches Receiver.Method format.
func (c *CleanOpaque) QualifiedMethod() {}

type GenericBox[T any] struct{}

// GenericBox.Open matches generic receiver method format.
func (b *GenericBox[T]) Open() {}

// BlockSize must be strictly positive.
type StatSpec struct {
	BlockSize uint64
}

// WaitGroup coordinates worker completion before returning.
func RunWithImportedType() {
	var wg sync.WaitGroup
	wg.Wait()
}

// HTTP and RPC over TCP/TLS with IPv4/IPv6 URLs and JSON/YAML payloads.
func AcronymDoc1() {}

// BitTorrent WebSeed and WebSocket transport on POSIX Unix/Linux/Darwin and Windows.
func AcronymDoc2() {}

// SQLite WAL uses AES/SHA/RSA/HMAC with UTF/DNS/CLI/EOF/HLS and AriaNg.
func AcronymDoc3() {}

// ANSI/CSI/OSC/SGR escapes and FD/PID/UID/GID/ACL/WAL/DST/CAS/FIFO/LIFO/LRU/TOCTOU.
func AcronymDoc4() {}

// ABI/FFI/IPC/TUI/GC/OS/IO/ID/OK and IDs/FDs/URLs are all valid prose starters.
func AcronymDoc5() {}

// Pre-slice and Windows-safe and OS-agnostic hyphenated starters are valid.
func HyphenatedDoc() {}

// A helper function that deliberately omits //kakera:syncclosure in prose.
func CommonWordDoc() {
	_, _ = buildVersion, buildCommit
}
