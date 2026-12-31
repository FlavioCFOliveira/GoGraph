// Package gen contains the ANTLR4-generated lexer and parser for openCypher 9.
//
// The sources in this package are produced by the ANTLR4 tool from the
// grammars in ../grammar/ and are not hand-edited.
//
// Regenerate with:
//
//	make generate-cypher-parser
//
// or manually:
//
//	java -jar ~/.antlr/antlr-4.13.1-complete.jar \
//	    -Dlanguage=Go -package gen -visitor \
//	    -o . \
//	    ../grammar/CypherLexer.g4 ../grammar/CypherParser.g4
//
// After generation, the post-processing step in scripts/fix-antlr-gen.py
// removes unreachable "goto errorExit" lines emitted by ANTLR so that
// "go vet ./cypher/parser/gen/..." passes without modifications to the
// grammar or the ANTLR tool itself.
//
// # Reuse of rule contexts
//
// ANTLR makes an object for each rule that a parse enters, more than ten for one operand.
// The same script gives [CypherParser] the field Contexts, and makes the constructor of
// each context take it from there. The type [Contexts] is written by hand, in contexts.go,
// which no generation touches. Nothing of this is edited in the generated file: a new
// generation repeats it, and the script fails when the output of ANTLR has another form.
//
// Tokens, leaves and lists of children are always new: the ANTLR runtime makes them, and
// GoGraph uses it as published.
package gen

//go:generate make -C ../../.. generate-cypher-parser
