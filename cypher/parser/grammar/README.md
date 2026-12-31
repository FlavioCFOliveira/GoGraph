# Cypher ANTLR4 Grammar (vendored)

This directory contains vendored ANTLR4 grammar files for the Cypher query
language, sourced from the community-maintained
[antlr/grammars-v4](https://github.com/antlr/grammars-v4) repository.

## Files

| File | Description |
|---|---|
| `CypherLexer.g4` | ANTLR4 lexer grammar — tokenises Cypher input into a token stream. |
| `CypherParser.g4` | ANTLR4 parser grammar — defines the full Cypher syntax tree over that token stream. |
| `NOTICE.txt` | Attribution and BSD-3-Clause licence text. |

## Source

- **Repository:** https://github.com/antlr/grammars-v4/tree/master/cypher
- **Pinned commit:** `284602b3f23ca54dc30778204ab7ae9e969145e9` (HEAD as of 2026-05-20)
- **License:** BSD-3-Clause
- **Original author:** Boris Zhguchev and contributors

These files are **not** an official openCypher artefact and are not endorsed by
the openCypher project or Neo4j.

## Local modifications

The vendored grammar is modified locally where the upstream lacks a construct
GoGraph supports. These changes are **not** in the pinned upstream and must be
re-applied after any upstream refresh:

- **FOREACH** — the `FOREACH` lexer token (placed immediately before `ID` to
  avoid shifting existing keyword token ids) and the `foreachSt` parser rule
  (`FOREACH LPAREN symbol IN expression STICK updatingStatement+ RPAREN`, added
  as the last parser rule and listed in `updatingStatement`). Implements the
  openCypher FOREACH updating clause.

- **EXPLAIN / PROFILE statement prefixes** (rmp #2721) — the `EXPLAIN` and
  `PROFILE` lexer tokens, placed immediately after `FOREACH` and before `ID` for
  the same reason FOREACH is there (they take the last keyword token ids and
  shift no keyword id above them); the optional prefix in `script`
  (`(EXPLAIN | PROFILE)? query SEMI? EOF`); and both tokens listed in the
  `symbol` parser rule.

  The `symbol` listing is **load bearing, not cosmetic**. Promoting two words to
  lexer tokens removes them from the accepted language wherever an identifier is
  legal, and `MATCH (explain) RETURN explain` parses at every revision before
  this change. Listing them in `symbol` (rather than in `reservedWord`, which
  would make `name` ambiguous) keeps them usable as variables, labels, property
  keys and map keys — which is also how Neo4j treats them. Removing the two
  alternatives from `symbol` and regenerating makes
  `TestPlanPrefix_IdentifiersSurviveTokenisation` fail on all seven of its cases,
  one of them with a parser panic.

  The prefix is spelt INLINE in `script` rather than as a rule of its own: a new
  parser rule shifts every later rule index, which invalidates the
  `CypherParserRULE_*` constants the patch appends by hand. An added alternative
  inside an existing rule shifts no rule index — `go vet` on the regenerated
  package and the identical `EnterRule` indices in the diff confirm it.

  The change DID shift ATN state numbers: adding an alternative to `script`,
  which is rule 0, moved every `p.SetState(N)` in every later rule by **+3** and
  every `AdaptivePredict` decision number by **+1**. `gen-patches.patch` pins
  absolute state numbers, so it stopped applying and was regenerated with those
  two offsets applied. Keyword token ids 1–89 are unchanged (`EXPLAIN`=90,
  `PROFILE`=91); `ID` and the literal/whitespace tokens below it moved by +2,
  exactly as FOREACH moved them before.

- **Keywords that are names too** (rmp #4007) — not a change of the grammar but of
  the generated parser, in `gen-patches.patch`: `Atom` and `NotExpression` take
  `CASE`, `NOT` and `all(x IN` as the alternative the grammar gives them, without a
  prediction, when the error strategy asks for it (`EagerKeywords`). The patch pins the
  alternatives 1 (`literal`), 3 (`caseExpression`) and 7 (`filterWith`) of `atom`, and the
  decisions 68 and 93: check them after any regeneration.

- **Postfix list operators** (rmp #2918) — the subscript/slice alternative is
  removed from `listExpression` (now `IN propertyOrLabelExpression` only) and
  moved into `propertyOrLabelExpression`:
  `propertyExpression (LBRACK (expression? RANGE expression? | expression) RBRACK (DOT name)*)* nodeLabels?`.
  Upstream allowed nothing after a subscript except another subscript, so
  `q[0].w` and `q[0]:Label` failed to parse. openCypher defines a postfix
  expression as a primary followed by any sequence of property lookups,
  subscripts and slices (`grammar/openCypher.bnf`, opencypher/openCypher
  `677cbafa`, lines 741–759). `propertyExpression` itself is unchanged,
  because REMOVE uses it and must not accept a subscript.

  No rule was added, so rule indices, the lexer, the tokens and the
  listener/visitor files are unchanged. ATN state numbers moved by **+11**, and
  `AdaptivePredict` decision numbers by **+1**, in every rule from
  `propertyExpression` onward; `gen-patches.patch` was regenerated with those
  offsets.

- **reduce()** (rmp #2923) — the `REDUCE` lexer token, placed immediately after
  `PROFILE` and before `ID` for the reason FOREACH is there; `REDUCE` listed in
  the `symbol` parser rule for the reason EXPLAIN and PROFILE are, so `reduce`
  stays usable wherever an identifier is; the `reduceExpression` parser rule
  (`REDUCE LPAREN symbol ASSIGN expression COMMA filterExpression STICK expression RPAREN`),
  added as the last parser rule; and `reduceExpression` as the last alternative
  of `atom`. It replaces a hand-written parser function that the ATN did not
  know, which made adaptive prediction reject `x[reduce(a = 0, y IN l | a)]`.

  The new rule takes rule index 93, the index the hand-written rule carried, so
  no rule index moved. The atom alternative is last so the Literal (1) and
  Symbol (11) alternatives the numeric-ID patch selects keep their numbers.
  `REDUCE` is token 92; `ID` and the literal/whitespace tokens below it moved by
  +1. ATN state numbers moved by **+2** in every rule before `atom` (the new
  rule's start and stop states) and by **+3** from `atom` onward (one state for
  the new alternative); no `AdaptivePredict` decision number moved.
  `gen-patches.patch` lost its reduce hunks and was regenerated with those
  offsets applied.

- **CALL { … } and COLLECT { … } subqueries** (rmp #2046, rmp #2047) — the
  `COLLECT` lexer token, placed immediately after `REDUCE` and before `ID` for
  the reason FOREACH is there; `COLLECT` listed in the `symbol` parser rule for
  the reason EXPLAIN, PROFILE and REDUCE are, so the `collect()` aggregate and
  every identifier spelt `collect` keep parsing; the inline alternative
  `CALL LBRACE regularQuery RBRACE` as the last alternative of
  `readingStatement`; and the inline alternative
  `COLLECT LBRACE regularQuery RBRACE` as the last alternative of `atom`.

  No rule was added, so rule indices and the listener/visitor files are
  unchanged. `COLLECT` is token 93; `ID` and the literal/whitespace tokens below
  it moved by +1. ATN state numbers moved by **+5** in every rule from
  `updatingStatement` to `nodePattern` and by **+10** from `mapProjection`
  onward (`atom` itself starts 10 states later). `readingStatement` gained an
  `AdaptivePredict` decision, because `CALL` no longer decides the alternative
  alone, but no existing decision number moved. `gen-patches.patch` was
  regenerated with every pinned state of 600 or above moved by +10; its
  `MultiPartQ` states, which precede `readingStatement`, did not move.

- **Numeric literals** (rmp #3204, rmp #3206) — replaced by rmp #4109, below.

- **Keywords as names** (rmp #3210) — every openCypher keyword GoGraph
  tokenises is listed in `symbol`, and `reservedWord` keeps only the words that
  are not openCypher keywords (CONSTRAINT, DO, FOR, REQUIRE, UNIQUE, MANDATORY,
  SCALAR, OF, ADD, DROP). openCypher `677cbafa` reserves no word: <keyword> is
  <non-reserved word>, which <identifier> admits. Where a keyword reading and a
  name reading are both viable, prediction takes the keyword's: `RETURN null`
  is the null literal.

- **Multi-part query** (rmp #3211, rmp #3205) — `multiPartQ` is
  `(readingStatement* updatingStatement* withSt)+ singlePartQ`, openCypher's
  oC_MultiPartQuery. Upstream had `readingStatement*` outside the group, which is
  why `gen-patches.patch` used to replace the generated `MultiPartQ()` with a
  hand-written body. That body decided by scanning tokens, so it misread a WITH
  after `CALL { … RETURN … }` and a keyword used as a name, and it looped
  forever when a WITH clause failed to parse. The patch no longer touches
  `MultiPartQ()`. The rule's ATN state count is unchanged, so no pinned state
  moved; `symbol` and `reservedWord` follow every patched rule.

- **SET property target** (rmp #3220) — the first `setItem` alternative is
  `atom (DOT name | LBRACK (expression? RANGE expression? | expression) RBRACK)* DOT name ASSIGN expression`,
  openCypher's <set property item> (`<postfix expression> = <value
  expression>`, `677cbafa` `grammar/openCypher.bnf`), so `SET l[0].q = 1`
  parses; it admitted only `atom (DOT name)+`. No rule or token was added. ATN
  state numbers moved by **+15** and `AdaptivePredict` decision numbers by
  **+4** in every rule after `setItem`; `gen-patches.patch` was regenerated with
  those offsets (`Atom`'s decision 70 → 74, every pinned state +15).
  `removeItem` is unchanged.

- **REMOVE property target and dynamic keys** (rmp #3221, rmp #3223) —
  `removeItem`'s second alternative is
  `atom (DOT name | LBRACK (expression? RANGE expression? | expression) RBRACK)*`,
  openCypher's <remove property item> (a <postfix expression>, `677cbafa`), so
  `REMOVE l[0].q` parses; it was `propertyExpression`. `setItem`'s first
  alternative takes one or more postfix operators instead of ending in
  `DOT name`, so a target may also end in a single-index subscript: the Neo4j
  5.24 dynamic-key form `SET n['k'] = v` / `REMOVE n['k']`. The visitor rejects a
  target ending in a slice. ATN state numbers moved by **+16** and
  `AdaptivePredict` decision numbers by **+5** in every rule after
  `removeItem`; `gen-patches.patch` was regenerated with those offsets
  (`Atom`'s decision 74 → 79).

- **USING planner hints** (rmp #2165) — the `USING`, `INDEX`, `JOIN`, `SCAN`
  and `SEEK` lexer tokens, placed after `COLLECT` and before `ID` for the
  reason FOREACH is there (tokens 94–98; `ID` and the literal/whitespace tokens
  below it moved by +5); all five listed in the `symbol` parser rule, so
  `MATCH (index) RETURN index` keeps parsing
  (`TestUsingHints_IdentifiersSurviveTokenisation`); and `matchSt` rewritten as
  `OPTIONAL? MATCH pattern (USING (symbol? INDEX SEEK? symbol COLON name LPAREN name RPAREN | SCAN symbol COLON name | JOIN ON symbol (COMMA symbol)*))* where?`.
  The pattern and WHERE are spelt inline rather than through `patternWhere`,
  which `EXISTS { }` and `COUNT { }` share and which must not accept a hint;
  the hint forms are inline alternatives, so no rule was added and rule
  indices and the listener/visitor files are unchanged. The optional symbol
  before INDEX admits `USING RANGE|TEXT|POINT INDEX` only so the visitor can
  refuse it with a message naming GoGraph's index kinds.

  ATN state numbers moved by **+39** and `AdaptivePredict` decision numbers by
  **+6** in every rule after `matchSt`; `gen-patches.patch` was regenerated
  from the raw generator output with those offsets (`Atom`'s state 685 → 724,
  its decision 79 → 85; `Literal`'s states 896 → 935 and its `NumLit`
  invoking state 890 → 929). The parse-error golden in
  `cypher/parser/twostage_test.go` lists the five new symbols.

- **CALL { … } IN TRANSACTIONS** (rmp #3201) — the `CALL LBRACE regularQuery
  RBRACE` alternative of `readingStatement` gained the optional suffix
  `(IN ID (OF expression ID)?)?`. TRANSACTIONS, ROW and ROWS are `ID` tokens
  checked by the visitor, so no token was added, no token id moved, and the
  three words stay ordinary identifiers. No rule was added.

  ATN state numbers moved by **+9** and `AdaptivePredict` decision numbers by
  **+2** in every rule after `readingStatement`; `gen-patches.patch` was shifted
  with those offsets (`Atom`'s state 724 → 733, its decision 85 → 87;
  `Literal`'s states 935 → 944 and its `NumLit` invoking state 929 → 938). The
  parse-error goldens are unchanged.

  `singlePartQ` then gained a second inline alternative,
  `readingStatement* CALL LBRACE regularQuery RBRACE (IN ID (OF expression ID)?)?`,
  so a query may conclude with a CALL subquery; the visitor admits only a unit
  subquery there, as Neo4j does. ATN state numbers moved by **+22** and
  `AdaptivePredict` decision numbers by **+4** in every rule after `singlePartQ`
  (`Atom`'s state 733 → 755, its decision 87 → 91; `Literal`'s state 944 → 966).
  The parse errors of other inputs are unchanged.

- **Concatenation operator `||`** (rmp #3368) — the `DOUBLEBAR : '||'` lexer
  token, placed after `SEEK` and before `ID` for the reason FOREACH is there
  (token 99; `ID` and the literal/whitespace tokens below it moved by +1), and
  `DOUBLEBAR` added to the operator set of `addSubExpression`
  (`multDivExpression ((PLUS | SUB | DOUBLEBAR) multDivExpression)*`), so `||`
  has the precedence of `+`, as in GQL (ISO/IEC 39075:2024 §20.23) and Neo4j
  Cypher 5/25. No rule or alternative was added: rule indices, ATN state numbers
  and `AdaptivePredict` decision numbers are unchanged, and `gen-patches.patch`
  applied without change.

- **Level of the predicates** (rmp #4100) — `predicateExpression` takes the place of
  `atomicExpression`, so no rule index moves. It is
  `addSubExpression (stringExpression | listExpression | nullExpression)*`, the operand of
  `comparisonExpression`; the right operand of `listExpression` and `stringExpression` is an
  `addSubExpression`; and `unaryAddSubExpression` takes a `propertyOrLabelExpression`. This is
  StringListNullPredicateExpression of openCypher 1.0.0-M23 (`007895af`,
  `grammar/basic-grammar.xml`). Upstream has the predicates as postfixes of the operand of a sign,
  tighter than the arithmetic. `=~` is the token `REGEX_MATCH` (100, after `DOUBLEBAR`; `ID` and the
  tokens below it moved by +1) and the last alternative of `stringExpPrefix`. ATN state numbers moved by
  **+1** in every rule after `stringExpPrefix`; no `AdaptivePredict` decision number moved.

- **Escapes of a string literal** (rmp #4101) — lexer only. `EscapeSequence` is EscapedChar of the same
  grammar: the octal escapes and the repeated `u` are gone.

- **Shortest paths** (rmp #4108) — the tokens `SHORTESTPATH` (101) and `ALLSHORTESTPATHS` (102), after
  `REGEX_MATCH` and before `ID`, both listed in `symbol`; and the rule `shortestPathPattern`, the last one (index
  94), as an alternative of `patternElem` in `patternPart`. The word was taken out of the text before, and given
  back by the name of the path.

- **The text as it is written** (rmp #4109) — the parser rewrote the text of a statement before the lexer. Its
  nine rewrites are gone, and the grammar reads what they stood for:

  | Rewrite | Now |
  |---|---|
  | `'x'` to `"x"` | `CHAR_LITERAL` is a string of any length |
  | `NOT NOT x` to `x` | `notExpression` is `NOT* comparisonExpression`, and every NOT is in the tree |
  | `CALL p YIELD x` to `CALL p() YIELD x` | an alternative of `queryCallSt` |
  | `a-1` to `a - 1`, `-0x1A` to `(-26)` | no number has a sign: `-` is always `SUB`, and `unaryAddSubExpression` is `(PLUS \| SUB)* propertyOrLabelExpression`; the visitor joins a minus to the number after it |
  | `*1..3` to `*-1..-3` | `DIGIT` precedes `ID` |
  | `2E-01`, `0.5` and `.05` to other spellings | `FLOAT` reads them |

  `DIGIT` is a number that is a word too (`42`, `0x1F`, `0o17`, `1_000`, `1e9`) and `FLOAT` has a point or a signed
  exponent; `numLit` takes both. `DIGIT` is listed in `symbol`, last, because such a word was always read as a name
  where only a name can stand: `(n:1)`, `$1`, `AS 1`. In `atom` it is a literal without a prediction: see `eagerAtom`
  in the patch. The numeric-ID hunks of the patch (`Literal`, `NumLit`, `RangeLit`) are gone.

  `DIGIT` and `FLOAT` moved before `ID`, so every token from there on has another id.

- **Line breaks in a string** (rmp #4120) — lexer only. `CHAR_LITERAL` and `STRING_LITERAL` take a line break, as
  StringLiteral of openCypher 1.0.0-M23 does (`007895af`, `grammar/basic-grammar.xml`: any character but the quote and
  the backslash). Upstream refuses it. No token id and no parser state moved.

## How to update

1. Identify the new commit hash:

   ```bash
   git ls-remote https://github.com/antlr/grammars-v4 HEAD
   ```

2. Download the updated grammar files:

   ```bash
   GRAMMAR_DIR=cypher/parser/grammar
   BASE=https://raw.githubusercontent.com/antlr/grammars-v4/<commit-hash>/cypher

   curl -fsSL "$BASE/CypherLexer.g4"  -o "$GRAMMAR_DIR/CypherLexer.g4"
   curl -fsSL "$BASE/CypherParser.g4" -o "$GRAMMAR_DIR/CypherParser.g4"
   ```

3. Update the pinned commit hash and date in both this `README.md` and
   `NOTICE.txt`.

4. Re-run code generation with the project Makefile target:

   ```bash
   make generate-cypher-parser
   ```

   The target runs ANTLR, then `scripts/fix-antlr-gen.py` (`go vet` clean-up,
   checkout-independent header normalisation, and the reuse of rule contexts of
   `gen/contexts.go`), then `goimports`, then
   re-applies the hand-written parser patches captured in `gen-patches.patch`
   (see `docs/tck/parser-report.md`: the keywords that are names too, in `Atom` and
   `NotExpression`). For an unchanged grammar this
   reproduces `cypher/parser/gen/` byte-for-byte.

   If a grammar change shifts the code the patches target, the `git apply`
   step will fail. In that case re-apply the affected hand edits manually,
   confirm `go test ./cypher/parser/...` and the full TCK still pass, then
   refresh the patch:

   ```bash
   git diff cypher/parser/gen/ > cypher/parser/grammar/gen-patches.patch
   ```

   **A clean `git apply` is not proof the patch is still correct.** Several
   hunks pin *absolute ATN state numbers* (`p.SetState(N)`). Adding a rule
   alternative inserts states, so every state in a rule defined *after* the
   edited one shifts, and a hunk can still match on line context while
   pointing at the wrong state. Task #2216 hit this: one added alternative in
   `subqueryExist`/`subqueryCount` shifted every later state by **+10**, and
   four hunks in `Literal`, `RangeLit`, and `NumLit` had to be corrected by
   hand even though the build and `go vet` were clean.

   Two practices contain this:

   - **Prefer adding an *alternative* to an existing rule over adding a new
     rule.** A new rule shifts every rule index after it, which invalidates
     the `CypherParserRULE_*` constants, and regenerates the listener and
     visitor files. A rule added last shifts no index, but still moves every
     ATN state by two.
     An added alternative leaves rule indices and those files untouched.
   - **Run `TestGenPatchBehaviours`** (`cypher/genpatch_behaviour_test.go`)
     after every regeneration. It pins each patched behaviour to a concrete
     result, which a compile check cannot do.
   - **Run `TestHandWrittenRuleInvokingStates`**
     (`cypher/parser/invoking_state_2899_test.go`) after every regeneration.
     A hand-written sub-rule call in the patch (`Literal`'s numeric-ID branch
     calls `NumLit()`) is preceded by `p.SetState(N)`, with `N` taken from the
     generated code, because antlr4-go requires every context's invoking
     state to be a rule-invocation state (rmp #2899). These are absolute
     state numbers: if a grammar change shifts them, the test fails. Re-read
     the numbers from the raw generator output and update the patch.

   To find the shift, compare state numbers between the pre-change generated
   file and the new one for a rule the patch touches; the delta is uniform for
   every rule after the edit.

5. Run the full test suite:

   ```bash
   go test -race ./...
   ```

6. Commit with a message of the form:

   ```
   chore(cypher): update vendored Cypher grammar to <short-hash>
   ```
