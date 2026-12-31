// Package parser translates the ANTLR4-generated Cypher parse tree into the
// typed AST defined in github.com/FlavioCFOliveira/GoGraph/cypher/ast. The generated sources (under
// cypher/parser/gen/) are produced by the ANTLR4 tool and must not be
// hand-edited.
//
// Build the parser from the grammar with:
//
//	go generate ./cypher/parser/...
//
// # Error Recovery Contract
//
// The parser uses ANTLR's default single-token insertion/deletion strategy
// (antlr.DefaultErrorStrategy). Under this strategy:
//
//   - On a syntax error the parser attempts to recover by either inserting a
//     missing single token or deleting the current token. This allows parsing
//     to continue past isolated mistakes and collect further errors.
//
//   - A maximum of [maxParseErrors] errors (currently 5) are collected per
//     parse. Once the cap is reached, additional errors are silently dropped.
//     This prevents cascading error floods on pathological inputs where a
//     single structural mistake causes the parser to mis-identify every
//     subsequent token as erroneous.
//
//   - When at least one error is present the parse tree may be partial: some
//     subtrees may have been constructed using the inserted/deleted tokens
//     produced by error recovery. Callers must not rely on the AST being
//     semantically correct when errors are returned.
//
//   - [Parse] returns only the first error. [ParseStrict] returns all
//     collected errors (up to the cap) and is intended for tooling such as
//     editors and linters that benefit from seeing multiple errors at once.
//
// # Concurrency
//
// [Parse] and [ParseStrict] are safe to call concurrently. Each invocation
// creates independent lexer, parser, and error-listener instances. Calls share
// what the parser remembers of the grammar (prediction.go), which changes no
// result, and hand on the rule contexts of a parse tree, below.
//
// # Reuse of rule contexts
//
// The parse tree lives from the parse to the end of the walk that makes the AST.
// The first stage of [ParseStatement] takes the contexts of its tree from a
// [gen.Contexts], which the next parse uses again. Only a parse that returns an
// AST from that stage gives it back, cleared; after an error, a refusal, a done
// context or a panic it is garbage. An idle one keeps at most
// [gen.MaxKeptContexts] contexts, some 128 KiB, and refers to no text. sync.Pool
// holds the idle ones: no more than there were parses at the same time, and the
// garbage collector frees them.
//
// So nothing that outlives a parse may refer to a context. The AST has no field
// for one, as package ast does not know ANTLR; its texts are strings, which are
// never written again, and its positions are numbers. The errors of this package
// hold strings and numbers too. The second stage, whose errors come from ANTLR's
// recovery, makes its own contexts.
package parser
