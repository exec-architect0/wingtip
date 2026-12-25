// Package grammar embeds the single static GBNF grammar used for
// llama.cpp-compatible servers. Exactly one file, no dynamic switching.
package grammar

import _ "embed"

//go:embed wingtip.gbnf
var GBNF string

// Grammar returns the embedded grammar text.
func G() string { return GBNF }
