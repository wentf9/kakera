package consumer

import "example.com/opaquedef"

// BadImplicitOpaqueConst 验证标量 //kakera:opaque 经隐式无类型常量赋值绕过构造器必须拦截。
func BadImplicitOpaqueConst() opaquedef.TaskGID {
	var id opaquedef.TaskGID = "raw-implicit" // want "禁止在包外通过无类型常量隐式构造 //kakera:opaque 类型 TaskGID"
	return id
}
