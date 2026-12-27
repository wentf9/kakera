package opaquedef

func testSamePkgConstructionAllowed() {
	_ = Token{id: "whitebox"}
	_ = new(Token)
	_ = TaskGID("whitebox")
}
