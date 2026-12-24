// Package cypherfront is the Cypher front-end battery of GoGraph's test framework
// (rmp #3671): the parser, the AST printer, semantic analysis and the plan
// translator, which read untrusted text, over the TCK feature files, the corpus of
// the examples and generated statements.
//
// # Responsibility and boundaries
//
//   - Print: Parse(Print(q)) is q again, and printing it gives the same text.
//   - Parse and ParseStrict accept the same statements, build the same AST and
//     report the same first error; EXPLAIN and PROFILE change only the plan mode.
//   - Bounds: nesting and operator chains far beyond any real statement end in an
//     error or a result, never in an exhausted stack.
//   - Fuzzing: no input panics, and every rejection is a typed error.
//   - Concurrency: goroutines parsing the same inputs build the same ASTs.
//   - AutoParam: a statement whose literals the plan cache extracts returns what
//     its literal form returns, also from a plan compiled for other literals.
//   - sema: statements with one deliberate defect raise the error the TCK names;
//     parameter types inferred from a plan and CheckParams agree.
//   - ir: every prefix of every DDL form is refused or planned, never a panic;
//     IsDDL and IsShow agree with the plan; Explain is deterministic; what a
//     translation allocates grows no faster than the statement.
//
// The package holds test files only (and this
// documentation): no exported API.
//
// # Concurrency contract
//
// The tests share no state beyond the input lists and the ASTs of the TCK
// statements, built once and only read.
package cypherfront
