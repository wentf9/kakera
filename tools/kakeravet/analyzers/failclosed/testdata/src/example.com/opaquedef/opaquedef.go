package opaquedef

//kakera:opaque
type Token struct { // want Token:"opaque"
	id string
}

//kakera:opaque
type Box[T any] struct { // want Box:"opaque"
	val T
}

//kakera:opaque
type TaskGID string // want TaskGID:"opaque"

//kakera:opaque
type Wrap struct { // want Wrap:"opaque"
	V int
}

func NewToken() Token {
	return Token{id: "ok"}
}

func NewTaskGID() TaskGID {
	return TaskGID("0123456789abcdef")
}
