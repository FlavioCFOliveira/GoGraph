# TCK Parser-Only Report

**Date:** 2026-05-22  
**Corpus:** openCypher TCK — opencypher/openCypher@main  
**Grammar:** antlr/grammars-v4, commit 284602b (BSD-3)  
**Runner:** `github.com/FlavioCFOliveira/GoGraph/cypher/tck`, test `TestTCKParserOnly`

---

## Summary

| Metric | Value |
|---|---|
| Total TCK scenarios (post Scenario Outline expansion) | 3 897 |
| Scenarios run against `parser.Parse` | **3 897** |
| Scenarios skipped at the parser gate | 0 |
| Pass rate on run scenarios | **100.0 %** |

Task #402 (Sprint 43) closed the last residual `grammar-gap-literal`
sub-classes. The parser tier is now at full conformance with the
openCypher TCK. See `docs/tck/DIVERGENCES.md` Category 1 for the
historical record of every skip reason that ever existed and the
mechanism that closed it.

This document focuses on **how the parser is assembled**: the checks
before the lexer, the visitor-level validation that lives in `cypher/parser/visitor.go`, and
the post-generation patches that must be reapplied after every ANTLR
regeneration.

---

## Reproducing

```bash
# Run the pass-rate gate (fails if any run scenario regresses):
go test -run TestTCKParserOnly ./cypher/tck/...

# View per-file pass/skip counts:
go test -v -run TestTCKParserOnly ./cypher/tck/...

# View skip-reason inventory (should show only "(run)" after task #402):
go test -v -run TestTCKParserOnlySkipCoverage ./cypher/tck/...

# Run with race detector (required in CI):
go test -race -run TestTCKParserOnly ./cypher/tck/...
```

---

## Before the lexer

The lexer reads the text of a statement as it is written. What runs before it
only refuses:

- `guardInput` (`cypher/parser/guard.go`) refuses a text that is too long, nests
  too deep, or has a string, an escaped name or a comment that never ends.
- `validateEscapes` (`cypher/parser/escape.go`) refuses an escape in a string that
  openCypher does not have, with its place.

Nine rewrites of the text stood here until rmp #4109, and a tenth for
`shortestPath()` until rmp #4108. `cypher/parser/grammar/README.md` says which
rule of the grammar took the place of each.

---

## Visitor-level validation (`cypher/parser/visitor.go`)

A few openCypher rules are enforced after the parse tree is built rather
than at the grammar level. Each is a small, contained check that returns
a `*SemaError` when the rule is violated. Because the parse-time error
contract is satisfied (the visitor's `SemaError` is returned from
`parser.Parse` exactly like a `ParseError`), the TCK accepts these as
compile-time `SyntaxError` outcomes.

| Validator | Rejects |
|---|---|
| `VisitMapPair` digit-prefix check | Map keys whose first byte is `[0-9]` (e.g. `{1B2c3e67:1}`). |
| `VisitAtom` | A word that begins with a digit and is no number: `9223372h54775808`, `0x`, `0xABZ`, `0o9`, `1f`. |
| `numberLiteral` | A number out of the range of its type. |
| `VisitCreateSt`, `VisitMergeSt` | `shortestPath()` and `allShortestPaths()`. |
| `VisitProjectionItem` + `containsBareRelChainPattern` | A `relationshipsChainPattern` appearing as a RETURN / WITH projection value or anywhere inside a function argument (such as `size((a)-[:REL]->(b))`). |
| `VisitSetItem` + `containsBareRelChainPattern` | A `relationshipsChainPattern` appearing on the right-hand side of `SET propertyExpression = …` or `SET variable = …` / `SET variable += …`. |

`containsBareRelChainPattern` is a recursive walker that treats
`*ast.ExistsSubquery`, `*ast.CountSubquery`, and the pattern field of
`*ast.PatternComprehension` as opaque (those constructs legitimately
contain a pattern).

---

## Post-generation parser patches

Several classes of surgical edits are applied to the ANTLR-generated parser
after each regeneration. They are **not** captured by the grammar (`.g4`)
files — they live in `cypher/parser/gen/cypher_parser.go` and the generated
visitor/listener files.

These edits are now captured as a single checked-in unified diff,
`cypher/parser/grammar/gen-patches.patch`, which the
`make generate-cypher-parser` target re-applies automatically (via
`git apply`) after the ANTLR run, the `scripts/fix-antlr-gen.py` post-process,
and `goimports`. As a result a clean `make generate-cypher-parser` reproduces
the checked-in `cypher/parser/gen/` **byte-for-byte** with no behaviour change.
The sections below document each patch class so the diff can be understood and,
if a future grammar change shifts the surrounding generated code, regenerated:
re-apply the edits by hand, then refresh the patch with
`git diff cypher/parser/gen/ > cypher/parser/grammar/gen-patches.patch`.

The pipeline, end to end:

```
ANTLR 4.13.1  →  scripts/fix-antlr-gen.py (vet clean-up + header normalise)
              →  goimports (import grouping)
              →  git apply cypher/parser/grammar/gen-patches.patch
```

### A. Keywords that are names too (rmp #4007)

`eagerAtom` and `predictNot`, at the end of `cypher_parser.go`, and their calls in
`Atom()` and `NotExpression()`: see `EagerKeywords`. `eagerAtom` also takes every
number for a literal. The numeric-ID workarounds that stood here were retired by
rmp #4109, which put `DIGIT` before `ID` in the lexer.

### B. COUNT { … } subquery rule (task #396)

The grammar gained a `subqueryCount` rule alongside `subqueryExist` so
expressions of the form `COUNT { (n)-->() }` and `COUNT { MATCH … }` parse
as `*ast.CountSubquery`. The corresponding visitor method
`VisitSubqueryCount` lives in `cypher/parser/visitor.go` and is regenerated
into the generated visitor interface; no manual fix-up is required.

### C. Chained-WITH rewrite (task #376) — retired by rmp #3211

`MultiPartQ()` in the generated parser was once patched to consume
`readingStatement*` segments interleaved with each `WITH` clause,
enabling `MATCH … WITH … MATCH … WITH … RETURN …` chains. rmp #3211 fixed
the grammar instead: `multiPartQ` is now
`(readingStatement* updatingStatement* withSt)+ singlePartQ`, openCypher's
oC_MultiPartQuery, so the generated `MultiPartQ()` is used unchanged and
`gen-patches.patch` no longer touches it.

### D. In-query CALL parentheses — retired by rmp #4109

`queryCallSt` has an alternative without parentheses before YIELD.

### E. `reduce()` expression (task #1426) — retired by rmp #2923

`reduce(acc = init, x IN list | expr)` was once parsed by a hand-written
`ReduceExpression()` function spliced into `cypher_parser.go`, reached from an
intercept in `Atom()` that fired when an identifier spelled `reduce` preceded
`(`. That function was invisible to the ATN, so adaptive prediction for any
decision that looked past a `reduce()` call rejected the `|` inside it:
`x[reduce(a = 0, y IN l | a)]` failed to parse, because the subscript-versus-slice
decision of a postfix list operator is one such decision.

Since rmp #2923 the construct is part of the grammar and this patch no longer
exists:

- `CypherLexer.g4` defines a `REDUCE` keyword token, immediately after `PROFILE`
  and before `ID`, so it shifts no keyword token id;
- `CypherParser.g4` lists `REDUCE` in `symbol`, so the word stays usable as a
  variable, label, property key and map key, and defines
  `reduceExpression : REDUCE LPAREN symbol ASSIGN expression COMMA filterExpression STICK expression RPAREN`
  as its last rule, reached from a last alternative of `atom`.

The rule is last so that it keeps rule index 93, the index the hand-written rule
carried; the `atom` alternative is last so that the Literal and Symbol
alternatives which section A selects by number keep their numbers. The change
moved every ATN state by +2 in the rules before `atom` and by +3 from `atom` on;
no decision number moved. The remaining hunks of `gen-patches.patch` were
re-offset accordingly.
