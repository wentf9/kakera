package subpkg

//kakera:buildvar
var disallowedInSubpkg = "nope" // want "禁止声明可变包级 var"

func Use() string { return disallowedInSubpkg }
