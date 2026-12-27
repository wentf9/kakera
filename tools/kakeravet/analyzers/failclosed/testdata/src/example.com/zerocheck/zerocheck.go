package zerocheck

import "sync/atomic"

// 合法 //kakera:failclosed 枚举
//
//kakera:failclosed
type Verdict uint8 // want Verdict:"failclosedenum"

const (
	VerdictDeny Verdict = iota
	VerdictAllow
)

//kakera:failclosed
type Mode string // want Mode:"failclosedenum"

const (
	ModeUnknown Mode = ""
	ModeStrict  Mode = "strict"
)

//kakera:failclosed
type DisallowCheck int

const (
	StateDisallowed DisallowCheck = 0
)

// 非法：缺少零值常量 (iota + 1)
//
//kakera:failclosed
type NoZero int // want "failclosed: 标记 //kakera:failclosed 的枚举类型 NoZero 必须定义代表最严/拒绝/无效语义的零值常量" NoZero:"failclosedenum"

const (
	NoZeroFirst NoZero = iota + 1
)

// 非法：零值常量包含放行语义词
//
//kakera:failclosed
type BadAllowZero int

const (
	ModeAllow BadAllowZero = 0 // want "failclosed: //kakera:failclosed 零值常量 ModeAllow 命名不得包含放行/有效语义词"
)

// 非法：零值常量未体现拒绝/无效语义
//
//kakera:failclosed
type BadNeutralZero int

const (
	ModeZero BadNeutralZero = 0 // want "failclosed: //kakera:failclosed 零值常量 ModeZero 命名必须显式体现拒绝/无效/未设置语义"
)

// 非法：不支持标量类型 float64
//
//kakera:failclosed
type BadFloat float64 // want "failclosed: //kakera:failclosed 不支持标量类型 BadFloat"

// 合法 //kakera:failclosed 结构体（全私有 + 正向门控）
//
//kakera:failclosed
type SecretBox struct {
	data  []byte
	wiped bool
	valid bool
}

// 非法 //kakera:failclosed 结构体（导出字段 + 孤立否定 bool）
//
//kakera:failclosed
type BadStruct struct {
	Allowed bool // want "failclosed: //kakera:failclosed 结构体 BadStruct 禁止导出字段 Allowed"
	wiped   bool // want "failclosed: //kakera:failclosed 结构体 BadStruct 含否定语义 bool 字段 wiped"
}

// 合法 //kakera:failclosed 封闭和类型接口（交由 sumexhaust 检查）
//
//kakera:failclosed
type SealedStep interface {
	sealedStep()
}

// 非法 //kakera:failclosed 非封闭接口
//
//kakera:failclosed
type PlainIface interface { // want "failclosed: //kakera:failclosed 不支持非封闭接口类型 PlainIface"
	Do()
}

// 非法 //kakera:failclosed 结构体（bypass / insecure / unverified 否定语义 bool 无正向门控）
//
//kakera:failclosed
type BadBypassBool struct {
	bypassAuth bool // want "failclosed: //kakera:failclosed 结构体 BadBypassBool 含否定语义 bool 字段 bypassAuth"
}

//kakera:failclosed
type BadInsecureBool struct {
	insecureMode bool // want "failclosed: //kakera:failclosed 结构体 BadInsecureBool 含否定语义 bool 字段 insecureMode"
}

//kakera:failclosed
type BadUnverifiedBool struct {
	unverified bool // want "failclosed: //kakera:failclosed 结构体 BadUnverifiedBool 含否定语义 bool 字段 unverified"
}

type MyBool bool

//kakera:failclosed
type BadNamedBoolStruct struct {
	bypassed MyBool // want "failclosed: //kakera:failclosed 结构体 BadNamedBoolStruct 含否定语义 bool 字段 bypassed"
}

//kakera:failclosed
type GoodNamedBoolStruct struct {
	valid MyBool
	wiped MyBool
}

//kakera:failclosed
type BadNegatedPositiveGate struct {
	wiped    bool // want "failclosed: //kakera:failclosed 结构体 BadNegatedPositiveGate 含否定语义 bool 字段 wiped"
	notValid bool
}

//kakera:failclosed
type BadPointerPositiveGate struct {
	revoked bool // want "failclosed: //kakera:failclosed 结构体 BadPointerPositiveGate 含否定语义 bool 字段 revoked"
	valid   *bool
}

//kakera:failclosed
type BadAtomicRevokedWithoutValid struct {
	revoked *atomic.Bool // want "failclosed: //kakera:failclosed 结构体 BadAtomicRevokedWithoutValid 含否定语义 bool 字段 revoked"
}

//kakera:failclosed
type BadAtomicPointerValid struct {
	revoked *atomic.Bool // want "failclosed: //kakera:failclosed 结构体 BadAtomicPointerValid 含否定语义 bool 字段 revoked"
	valid   *atomic.Bool
}

//kakera:failclosed
type GoodAuthorizedWithValid struct {
	valid   bool
	revoked *atomic.Bool
}
