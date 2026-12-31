# Plan-cache literal extraction: design (rmp #2399)

**Status:** agreed by the user on 2026-12-03 with every recommendation (D1–D7 option a), and implemented. This document describes the code as built; §10 lists where the implementation refined the original proposal. On 2026-12-31 D3, D5 and D6 changed (rmp #4248): the literals of writing statements, negative numbers and plain floats are extracted too. §11 holds the evidence for that.
**Base:** `77051b9e`. The plan cache is S3-FIFO (#3047). Unaliased columns are named by their source text (#3213).
**Evidence for the problem:** `docs/benchmarks/plan-cache-literal-miss-2026-08-10.md`. A miss costs 1.61× the latency and 4.53× the allocations of a hit. This penalty applies only when the number of distinct statement texts exceeds `DefaultPlanCacheCapacity` (1024).

## 0. Starting point and what is already wrong

GoGraph already has a partial extraction pass. `parser.StripLiterals` (`cypher/parser/strip.go`, #2412) is a hand-written byte scanner. It rewrites **string** literals to ``$`  auto_N` `` while the scanner is inside a region that a `MATCH` or `WHERE` keyword opened. `Engine.parseAndAnalyseContext` (`cypher/api.go:5923`) keys the cache on the rewritten text. When the rewritten text fails to compile, it falls back to the raw text. Integers are not extracted, so the benchmark in #2399, which uses `{id: <int>}`, still misses.

Two throwaway spikes, run on this base and then deleted, show that the current pass is not result-identical. Neither defect is covered by the TCK.

1. **Lost or changed errors.** On an empty graph, each of the following queries returns no error, because the literal is hoisted before `sema.Analyse` can inspect it:
   * `MATCH (n) WHERE NOT 'a' RETURN n`
   * `… WHERE 'a' AND true …`
   * `… WHERE 1 IN 'a' …`
   * `… WHERE 'a'.foo = 1 …`
   * `… WHERE properties('a') = {} …`

   The first four raise a compile-time `SyntaxError.InvalidArgumentType` on the raw text, as Boolean1–4 [8], List5 [42] and Map1 [6] require. In `WHERE`, `properties('a')` raises a runtime error on the raw text over a non-empty graph. The rewrite must reproduce whichever error the raw text raises. The checks that are bypassed are `nonBooleanLiteralKind`, `nonListLiteralKind` and the property-receiver check (`cypher/sema/analyse.go:1640`, `:1650`, `:1666`, `:1601`), together with `checkFunctionArgTypes` (`:2853`).
2. **Wrong column names.** In `RETURN any(x IN ['a','b'] WHERE x = 'a')`, the quantifier's `WHERE` switches the scanner on inside a `RETURN`. The column is then named ``any(x IN ['a', 'b'] WHERE x = $`  auto_0`)``, and the `'b'` variant shares the same entry. The source map (`cypher/parser/source_map.go`) maps spans back to the text that was **parsed**, which is the stripped text and not the text the user wrote.

A third defect concerns name collision: see §1.3.

This design extends extraction to integers and closes all three defects with the same mechanism.

## 1. The extraction pass

### 1.1 Where it runs: before the parse, on the text

The pass must stay at the text level, before the parser runs. On the point-lookup query, parsing costs 15.0 µs, while analysis and translation together cost about 1 µs (`strip.go` header; `docs/cpu-vs-neo4j-memgraph-2026-08-11.md` §6). An AST-level pass, as in Neo4j, would still parse every distinct text and so would recover only a small part of the 20.3 µs that a miss costs. GoGraph has no parse cache: no symbol named `parseCache` or `astCache` exists in `cypher/`. The ANTLR lexer cannot do this job, because its number tokenisation is context-dependent: the `DIGIT` rule in `CypherLexer.g4:196` admits a leading `-`, and `ID` admits a leading digit. For that reason the hand-written scanner is kept.

The design has two stages.

**Stage A. Scanner (runs on every statement, hit or miss).** `StripLiterals` is extended as follows. It keeps its existing region machine, comment and backtick skipping, and unterminated-string refusal.

* **Regions.** A clause keyword begins a region, and the region decides what is extracted:

  | Region | Begins at | Extracted |
  |---|---|---|
  | value | `MATCH`, `WHERE` | strings and unsigned integers anywhere, by the rules below; negative numbers and floats only as a whole operand |
  | pattern | `CREATE`, `MERGE` | the whole value of an entry of a node's or relationship's property map |
  | assignment | `SET`, also after `ON CREATE` and `ON MATCH` | the whole right side of `n.p = …` |
  | none | every other clause keyword | nothing |

  A word spelled as a clause keyword is no keyword as a label, a relationship type, a property or a map key: `(:Order {limit: 5})`.
* **Whole operand.** Outside a comparison, an `IN` list and a pattern's map, the gate refuses a placeholder, and the statement then shares nothing. So a negative number or a float is extracted in the value region only when the text around it shows such a place: `=`, `<`, `>`, `WHERE`, `AND`, `OR`, `XOR` or `NOT` before it, or its place in an `IN` list or in the map of a pattern; no arithmetic operator after it; and not inside an item of a `RETURN` or `WITH`. In every other place it stays in the text, and the other literals of the statement are shared as before.
* **Whole value.** In the pattern region `:` stands before the literal and `,` or `}` after it, in a map directly in the pattern. In the assignment region `name =` stands before it, and `,`, `;`, a closing bracket, a clause keyword or the end of the text after it. `CREATE (n {k: 5 + 1})`, `CREATE (n {k: [5]})`, `SET n.p = 5 + n.q`, `SET n['k'] = 5` and `SET n += {k: 5}` keep their literals.
* **Strings.** By the region.
* **Integers.** A token is extracted only if all of the following hold:
  * it is a decimal digit run, either `0` alone or starting with 1–9;
  * it fits in `int64`;
  * the preceding byte is not an identifier byte, not a non-ASCII byte, not `.` and not `$`;
  * the following byte is not an identifier byte, not a non-ASCII byte and not `.`. This covers `_`, `e`/`E`, the `f`/`d` suffixes and `x`/`o`; a digit run glued to such a byte is consumed whole and left alone;
  * the nearest significant byte before it (skipping white space) is not `+`, `*`, `.`, `$` or `{`; it is not a `,` inside a brace that has seen no `:`; and it is not a `:` outside a map brace. A `:` outside a map brace introduces a label or type name, which GoGraph's `ID` token lets a digit run spell.

  The value comes from `strconv.ParseInt(tok, 10, 64)`, the call the parser's `parseInt` makes for a decimal integer (`cypher/parser/visitor.go`).
* **Floats in common notation.** `d+.d+`, without a leading zero before another digit, by the same adjacency rules. The value comes from `strconv.ParseFloat(tok, 64)`, the call of the parser's `numberLiteral`.
* **Negative numbers.** A `-` before a number belongs to it, whatever white space stands between, when the place is that of a whole operand or value. The placeholder takes the place of both. The value is that of `"-" + tok`, as in the parser (`VisitUnaryAddSubExpression`), so `-9223372036854775808` and `-0.0` keep their values.
* Every other numeric form stays in the text unchanged: hexadecimal, octal, exponent, `_`-separated, suffixed, `.5`, or overflowing (see decision D3).
* **Booleans and `null`** are never extracted (§2, items S11 and S12).
* **The placeholder carries the kind.** The placeholder is ``$`  auto_<k><n>` ``, where `<k>` is `s` for a string, `i` for an integer or `f` for a float, and `<n>` is the literal's ordinal in text order, shared across the kinds. This places the literal's kind in the key (§3). The scanner returns `[]parser.AutoParam{Name, Str, Int, Float, Kind}`.
* **Fast reject.** A query with no quote and no digit returns at once (`strings.IndexAny`), without allocating.
* **A pure function.** Given the same input it returns the same stripped text and the same ordered list of `(name, kind, value)`. It allocates only on output and has no state.

**Stage B. AST gate (runs once per stripped shape, on its cache miss).** The stripped text is parsed, and the resulting AST is walked. The shape is admitted only if both of the following hold:

1. Every name the scanner produced occurs **exactly once** as an `*ast.Parameter` node, and no other `*ast.Parameter` carries the reserved prefix. This proves that the parser saw each replacement as a value expression at the position the scanner assumed.
2. Every such node sits in an **admitted position** (§2.1). The list is a whitelist: a position that is not listed is declined. The same pattern appears in `pruneExprSafe` (`cypher/vle_prune_plan.go:204`), where an expression form that has not been reviewed is declined.

The gate is `parser.AutoParamsAdmitted` (`cypher/parser/strip_gate.go`). It runs inside `compilePlanCacheEntryContext` for every key text that contains a placeholder. If the shape is admitted, the entry is the ordinary compilation of the stripped text. If it is declined, the entry is still that compilation, with `literalSensitive` set. If the stripped text fails to parse or translate, a marker `{literalSensitive, compileErr}` with no plan is stored under the stripped key. That execution, and every later one with the same stripped key, is then keyed and compiled on the **raw** text, exactly as it would be without extraction. The marker is still the compilation of its own key text, so it remains a correct entry for anyone whose raw text equals that key (§3.2). A statement that the semantic analysis refuses is `literalSensitive` too: its error shows a line and a column, which must be those of the text as written. The marker makes the decision once per shape. The current code repeats the failed compilation of the stripped text on every execution.

### 1.2 How values reach execution

`mergeAutoParams` (`cypher/plan_cache.go`) takes the scanner's typed list (`[]parser.AutoParam`; before #2399 it took a `map[string]string`) and produces `expr.StringValue`, `expr.IntegerValue` or `expr.FloatValue` values. It keeps its contract: the caller's map is never mutated, and when nothing was extracted the original map is returned without allocating. `checkParamTypesCached` (`cypher/api.go:2395`) keeps its `IsAutoParam` exemption. A type-incompatible literal still compares false instead of raising the error that a user parameter raises.

### 1.3 Keeping out of the user's parameter namespace

openCypher 677cbafa defines `<parameter name> ::= <separated identifier>`, and `<separated identifier>` includes `<delimited identifier>` (`grammar/openCypher.bnf:985`, `:1235`). A backtick-quoted user parameter can therefore contain spaces. ``$`  auto_0` `` is legal user syntax, and in that case `mergeAutoParams` would overwrite the user's value. The guard is that `StripLiterals` refuses to rewrite any query whose text contains the prefix `  auto_` (one `strings.Contains`). Such a query is keyed on its raw text. An unquoted name cannot contain a space, so this check excludes every collision.

## 2. Suppression positions

### 2.1 Admitted positions (the whitelist the gate enforces)

| # | Position | Grammar (677cbafa `openCypher.bnf`) | Why the value alone determines the meaning |
|---|---|---|---|
| A1 | The value of a property key-value pair in a node or relationship pattern of `MATCH`, `OPTIONAL MATCH`, `CREATE` or `MERGE`; in `CREATE` and `MERGE` not in a map with a value that is written as a map, or as a list with a map, a list or a `null` in it | `<property key value pair> ::= <property name> <colon> <value expression>` (`:398`) | A `<value expression>` admits `<general parameter reference>` (`:776`). The planner treats a pattern-map parameter the same as a literal: `astLiteralToValue` (`cypher/api.go:15697`), `foldableKeyExpr` (`cypher/correlated_seek_plan.go:340`) and `columnarConstValue` (`cypher/api.go:21280`) each accept `*ast.Parameter`. For `CREATE` and `MERGE` see §11. |
| A2 | A direct operand of `=`, `<>`, `<`, `<=`, `>`, `>=`, `STARTS WITH`, `ENDS WITH`, `CONTAINS` anywhere in a `MATCH`/`WHERE` region (including a quantifier's `WHERE` inside an aliased projection item), **except** when the other operand is a `COUNT { … }` subquery, and except the middle operand of a chained comparison (`a < $p < b`), which the parser shares between two operators and the gate therefore sees twice. The scanner never rewrites the literal after `STARTS WITH` / `ENDS WITH`, because their `WITH` keyword ends its region; the gate admits such a placeholder all the same. | `<comparison predicate>`, `<starts with operator>`, `<ends with operator>`, `<contains operator>` (`:671`, `:706`–`:713`); operands are value expressions | `numericOperand` / `stringOperand` (`cypher/range_seek_plan.go:1109`, `:808`) resolve a parameter from `params` at build time. `CheckSchema`, the only comparison check that depends on literal kind (`cypher/sema/schema_check.go:349`), is not called on the engine path: `compilePlanCacheEntryContext` calls only `sema.Analyse` (`cypher/api.go:6007`). The `COUNT` exception keeps the bounded-count peephole, which matches only `*ast.IntLiteral` (`cypher/expr/eval.go:1660`, `:1691`). |
| A3 | An element of a list literal that is the right operand of `IN` in `WHERE` | `<in operator>` (`:715`); `<list literal>` (`:1191`) | `nonListLiteralKind` inspects the list itself, which stays a `ListLiteral` (`analyse.go:1650`). The key-set seek and `boundListLength` accept parameter elements (`foldableSetElementExpr`, `correlated_seek_plan.go:325`; `index_nested_loop_plan.go:457`). The list length remains in the key. |
| A4 | The whole right side of `<expression>.p = …` in `SET`, `ON CREATE SET` and `ON MATCH SET` | `<set property item> ::= <postfix expression> <equals operator> <value expression>` (`CypherParser.g4`, `setItem`) | See §11. |

Any additional admitted position is decision D4.

### 2.2 Suppressed positions

Each position is listed with its grounding and with the GoGraph site that depends on the literal. "Scanner" means the token is never rewritten. "Gate" means a rewrite in that position causes the shape to be declined.

| # | Position | Grounding | GoGraph site | Enforced by |
|---|---|---|---|---|
| S1 | Map keys and property names | `<property key value pair> ::= <property name> …`; `<property name> ::= <identifier>` (`:398`, `:991`); `<field literal> ::= <field name> <colon> <literal>`, `<field name> ::= <identifier>` (`:1209`, `:994`). Names are identifiers, not literals. | none (an identifier is never a literal token) | Scanner: only quoted and digit tokens are rewritten; backticks are skipped |
| S2 | Labels and relationship types | `<label name> ::= <identifier>` (`:988`); `<is label expression>` (`:574`) | none | Scanner, as for S1 |
| S3 | Any literal inside an **unaliased** projection item | `<return item> ::= <value expression> [ <return item alias> ]` (`:209`). TCK Return4 [4]–[6], Return6 [6] and Graph5 [5] name the column after the item's source text. | `ast.ProjectionItem.Text`, built from the parsed text (`cypher/parser/visitor.go:33`, `source_map.go`) | Scanner: regions after `RETURN`/`WITH` are off. Gate: a placeholder under an item with no alias is declined. This closes defect 2. |
| S4 | Every literal in `RETURN`, `WITH`, `ORDER BY`, `UNWIND`, `REMOVE`, `DELETE`, `CALL` and `FOREACH … IN`; in `CREATE`, `MERGE` and `SET` every literal outside A1 and A4: `SET r += {…}`, `SET n = …`, list and map values, and operands and arguments inside a value | Excluded clause by clause after the #2412 TCK regressions: the procedure argument in Call2 and `SET r += {…}`. Call2 [5]–[6] raise compile-time `InvalidArgumentType` on a literal procedure argument. Delete5 [9] raises it on `DELETE 1 + 1`. | `checkDeleteExpr`, `checkWholeEntitySetRHS` (`analyse.go`: `SET n = 5` is a compile-time error), `literalPropValue` (`exec/prop_map.go`: a list is decoded from its printed text) | Scanner regions (`classifyClauseKeyword`, `wholePropertyValue`, `wholeAssignedValue`) and gate |
| S5 | `SKIP` / `LIMIT` / `OFFSET` | ReturnSkipLimit1 [7], [9], [11] and ReturnSkipLimit2 [12], [13], [16], [17] require a **compile-time** error for a negative or float literal. [6], [8], [10], [11], [14] and [15] require a **runtime** error for the same value passed as a parameter, so extracting it changes the error phase. | `checkProjectionSkipLimit` (`analyse.go:1498`); `intExpr` → `NewSkip`/`NewLimit` constant fold (`ir/translator.go:956`; `ir/with.go:937`–`:980`, also Top fusion) | Scanner (`SKIP`/`LIMIT` turn the region off) and gate (not in the whitelist) |
| S6 | Variable-length bounds `*m..n` | `<lower bound path length>`, `<upper bound path length>`, `<fixed path length> ::= <unsigned decimal integer>` (`:459`–`:466`). These are syntax, not value expressions, so a parameter is not admitted. GoGraph: `rangeLit : MULT numLit? (RANGE numLit?)?` (`CypherParser.g4:494`). TCK Match4 and Match5. | `VisitRangeLit` (`visitor.go:1459`), `matchApplyVarLengthRelFilter` (`ir/match.go:2111`), `collectPruneVLE` (`vle_prune_plan.go:49`) | Scanner: a digit run preceded (after spaces) by `*` or `..` is not rewritten. Gate: a parse failure marks the shape `literalSensitive`. |
| S7 | Quantifier bounds `{m}`, `{m,n}` | `<fixed quantifier>`, `<general quantifier>` (`:451`–`:455`), unsigned decimal integers | not supported by the vendored grammar | Scanner: a digit run directly after `{`, or after `,` inside a `{` that has no `:`, is not rewritten. Gate: a parse failure marks the shape. |
| S8 | The operand of `AND`, `OR`, `XOR`, `NOT`; the right side of `IN` when it is not a list literal; the receiver of `.prop` | Boolean1–3 [8] and Boolean4 [4] (compile-time `InvalidArgumentType` for non-boolean literals); List5 [42] (`1 IN <non-list literal>`); Map1 [6] and Graph6 [9] (property access on a non-map) | `nonBooleanLiteralKind` (`analyse.go:1905`), `nonListLiteralKind` (`:1927`), receiver check (`:1601`) | Gate (not admitted). Closes defect 1. |
| S9 | Function and procedure arguments, including `point()` and the temporal constructors | Graph9 [5]–[7] (`properties(1)` is a compile-time error); Call2 [5]–[6] | `checkFunctionArgTypes` (`analyse.go:2853`). `isStatementConstantCall` (`expr/callsite.go:140`) folds temporal calls and accepts parameters, so extraction would be result-neutral there. GoGraph does not fold `point()`. | Gate (not admitted). Admitting temporal arguments is part of decision D4. |
| S10 | List elements outside A3, including quantifier sources | Quantifier1–4 [15]: `none(x IN ['a'] WHERE x % 2 = 0)` is a compile-time `InvalidArgumentType` | `inferListElementType` → `checkQuantifierPredicateTypes` (`analyse.go:473`, `:521`) | Gate (not admitted) |
| S11 | `null` | Comparison and `IS NULL` semantics differ from those of a value. Memgraph keeps `NULL` in the text (`stripped.cpp:179`), and Neo4j has no `NullLiteral` case (`literalReplacement.scala:77`–`:150`). | `nullKeyEquality` (`seek_set_plan.go:379`), `foldableSetElementExpr` (`correlated_seek_plan.go:325`), `PropMapHasNullLiteral` (`exec/prop_map.go:251`) | Scanner (keywords are never rewritten) |
| S12 | `true` / `false` | A boolean literal is kind-checked by `nonListLiteralKind` (`analyse.go:1927`). With only two values, the gain is at most 2^k shapes. Memgraph keeps the spelling in its key (`stripped.cpp:179`–`:185`); Neo4j does not extract booleans. | as listed | Scanner |
| S13 | Subscript and dynamic-key positions: `x[1]`, `n['k']`, slices, and the dynamic-key `SET n['k'] = …` form | `<dynamic element reference>`, `<slicing>` (`:755`–`:765`). Neo4j suppresses `ContainerIndex(_, StringLiteral)` (`literalReplacement.scala:105`). In GoGraph the dynamic-key SET form is resolved in the parser (`visitor.go:786`, rmp #3223). | `foldWriteTarget` (`visitor.go:786`) | Gate (not admitted); `SET` is also off in the scanner |
| S14 | `INF`, `INFINITY`, `NAN`; a minus that is an operator, or stands before a number that is part of a larger expression (`n.x - 5`, `-5 + n.x`, `round(n.x, -1)`) | `<signed numeric literal> ::= [ <minus sign> ] { <unsigned numeric literal> \| INF \| INFINITY } \| NAN` (`:1128`). `-9223372036854775808` is valid only as a signed whole (Literals2 [9], [10]; Literals3 [16], [17]; Literals4 [9], [10]). | `VisitUnaryAddSubExpression` (`parser/visitor.go`) joins the minus to the number | Scanner (`wholeOperand`; decision D6); the `INF`/`NAN` keywords are never rewritten |
| S15 | Number forms other than the plain decimal integer and `d+.d+`: hexadecimal, octal, exponent, `_`-separated, `f`/`d` suffix, `.5`, leading zero, overflowing | Literals2–5. The overflow and malformed cases are compile-time errors: `IntegerOverflow`, `InvalidNumberLiteral`, `FloatingPointOverflow`. | `VisitNumLit`, `numberLiteral` (`visitor.go`) | Scanner: the token is left unchanged, so the parser and its errors see it exactly as before (decision D3) |

### 2.3 Every constant-folding and literal-typing site found in the planner and analyser

These sites were found by searching for every reference to `ast.{Int,Float,String,Bool,Null,OverflowInt,List,Map}Lit*` outside the tests (35 files), together with every `fold` site, and classifying each one. **Literal-sensitive** means that replacing the literal with a parameter changes a result, an error or its phase. **Plan-quality** means that the result is identical but an optimisation stops firing. **Neutral** means that a parameter is handled in the same way.

| Site | Class | Covered by |
|---|---|---|
| `sema/analyse.go:1498` `checkProjectionSkipLimit` | Literal-sensitive | S5 |
| `ir/translator.go:956` `intExpr`; `ir/with.go:937`, `:948`, `:961`–`:980` (Skip/Limit/Top fold) | Literal-sensitive (static bound) | S5 |
| `sema/analyse.go:1905` `nonBooleanLiteralKind`, `:1927` `nonListLiteralKind` (called at `:1640`, `:1643`, `:1650`, `:1666`) | Literal-sensitive | S8 |
| `sema/analyse.go:1601` property access on a literal receiver | Literal-sensitive | S8 |
| `sema/analyse.go:473` `inferListElementType`, `:521` `checkQuantifierPredicateTypes` | Literal-sensitive | S10 |
| `sema/analyse.go:2853` `checkFunctionArgTypes` | Literal-sensitive | S9 |
| `sema/analyse.go:975` `checkWholeEntitySetRHS`, `:1014` `checkDeleteExpr` | Literal-sensitive | S4 |
| `sema/analyse.go:620` `inferProjectedType` (WITH scope typing) | Literal-sensitive | S3/S4 |
| `sema/analyse.go:1823` `OverflowIntLit` | Literal-sensitive | S14/S15 |
| `parser/visitor.go:1459` `VisitRangeLit` | Syntax-only | S6 |
| `parser/visitor.go:1953` T937 float reconstruction; `:2904` `VisitNumLit`; `:3497` `separatedNumericLiteral` | Literal-sensitive (token form) | S15 |
| `parser/visitor.go:786` dynamic-key SET | Literal-sensitive | S13 |
| `parser/visitor.go:33` / `source_map.go` projection text | Literal-sensitive (column name) | S3 |
| `expr/eval.go:1660`, `:1691` bounded `COUNT{} = k` peephole | Plan-quality | A2 exception |
| `sema/schema_check.go:349` `checkBinaryOp` | Literal-sensitive, **not on the engine path**; removed since (rmp #3616) | none needed |
| `sema/types.go:262` `InferType` | Not called by `Analyse`; only from tests since rmp #3616 | none needed |
| `range_seek_plan.go:808`, `:1109`; `api.go:15697` `astLiteralToValue`; `api.go:21212`, `:21280` columnar constants; `correlated_seek_plan.go:325`, `:340`; `index_nested_loop_plan.go:457`; `expr/callsite.go:140` | Neutral (each resolves `*ast.Parameter` from `params`) | A1–A3 |
| `seek_set_plan.go:379` `nullKeyEquality`; `exec/prop_map.go:196`, `:251` null handling | Literal-sensitive (null) | S11 |
| `vle_prune_plan.go:204` `pruneExprSafe` | Neutral (accepts `*ast.Parameter`) | none |
| `pattern_eval.go:1695` `constantPropMap` | Plan-quality (a constant map is evaluated once) | Measured under AC4 |
| `mapLiteralHasNonLiteralValue`, `buildPropsEvalFn` (`api.go`); `allMapValuesLiteral` (`ir/writes.go`); `exec/merge*.go`, `exec/create_node.go`, `exec/create_relationship.go`, `exec/prop_map.go` | Neutral for a whole value of a pattern's map (§11); literal-sensitive in a list, whose printed text is decoded | A1, S4 |
| `exec/set_all.go`, `buildMapEvalFn` (`api.go`) | Write path | S4 |
| `SetProperty` (`exec/set.go`), `setIndependence` (`set_list.go`) | Neutral (the value is evaluated as an expression in both forms) | A4 |
| Generic walkers that treat a literal as a leaf: `sema/analyse.go:546`, `:1523`, `:1956`, `:2181`, `:2280`, `:2337`, `:2400`, `:2472`, `:2542`, `:2608`, `:2683`, `:2761`; `ir/anonnames.go`, `ir/with.go:256`, `:810`, `ir/aggregation.go`, `ir/nondeterministic.go:89`, `ir/match.go:43`, `:512`, `ir/pattern_comprehension.go:211`, `ir/ddl_parser.go:451`; `api.go:10266`, `:10409`, `:13234`, `:14977`, `:16450`, `:18299`, `:18360`, `:18415`; `reorder_order_safety.go:237`; `pattern_eval.go:1434`, `:1652`, `:1784` | Neutral (every one has a `*ast.Parameter` leaf case or an equivalent default) | none |

## 3. The cache key

### 3.1 Definition

The key is the stripped text, in which every placeholder name carries its literal's kind (`s`, `i` or `f`) and its ordinal. The key therefore equals the stripped text together with the ordered list of extracted value types, which is the form the task asks for, and it needs no separate type vector. The cache map stays `map[string]int32` and is compared on the **full string** (`plan_cache.go`, `s.by[key]`). The `maphash` value only selects a shard. Two keys that collide on the hash are still two different entries. This gives the same guarantee as Memgraph's `HashedString`, whose `operator==` compares both the hash and the full text (`stripped.hpp:38`).

### 3.2 Why a key can never serve another query's plan

1. **An entry is always the compilation of its key.** For every entry `E` stored under key `K`, `E = compile(K)`, with no exceptions: the plan, the sema verdict, the column names (taken from `K`'s text), and `paramTypes`. A `literalSensitive` marker is also `compile(K)`, with one flag added. Two queries can therefore share an entry only if they share a text, and a text that two queries share yields a plan that is correct for both, provided the values are bound correctly.
2. **The values are bound by name, per execution, and are never stored.** The plan refers to ``$`  auto_i0` `` and so on. Each execution supplies its own values through a fresh map. Placeholders are numbered by position, so two queries that share `K` have their literals at the same positions with the same kinds.
3. **Meaning is preserved at every admitted position.** At A1–A4 the result depends only on the value (§2.1, §11), and the gate refuses any shape that has a placeholder anywhere else (§1.1, Stage B). A shape whose stripped form would change an error, its phase, or a column name is never admitted.
4. **A literal that changes a plan choice.** The cached plan is built without any value, because `compile(K)` sees only placeholders. Every value-dependent choice is taken during the per-execution build, from `params`. Examples:
   * index or range seek selection: `numericOperand`, `stringOperand`, `astLiteralToValue`;
   * the cardinality gates for the reorder and anchor swap, `computeReorderSwaps` / `computeAnchorSwaps`, which run per query over the memoised candidates;
   * temporal folding, once per statement (`callsite.go:140`).

   `foldBoundSeekKeys` moves the `*ast.Parameter` node and never its value (`correlated_seek_plan.go:82`–`:86`). Peepholes that fire only on a literal either:
   * stay literal because they are suppressed: the `COUNT` bound, and SKIP/LIMIT; or
   * do not fire on the shared plan, which costs plan quality but never correctness: `constantPropMap`.

   No peephole folds a placeholder's value into the shared plan. This is the property that user parameters already depend on.
5. **Kind is part of the key.** `{id: 1}` and `{id: '1'}` produce different keys. Within the admitted positions only the value matters, so the kind tag is not needed for correctness. It is kept because it is free and it removes any dependence on that argument: `paramTypes` inference and the numeric seek companions then always see a fixed kind.
6. **Schema changes.** A schema change still clears every entry through `ClearPlanCache` and the generation check in `loadOrStoreAt` (rmp #2854), markers included.

## 4. Interaction with existing caches and memos

* **Parse cache:** none exists. The plan cache is the only front-end cache.
* **`planCacheEntry` eager memos.** These are `reorderCandidates`, `anchorSwapCandidates`, `pruneVLE`, `pushedSeekHints`, `containsWrite`, `notifications` and `paramTypes` (`api.go:5662`). Each is a pure function of the plan (and of the index schema), and each is computed inside `compile(K)`. They do not change. `paramTypes` now also covers placeholders; the check skips them (§1.2).
* **Lazy memos:** `scalarUse`, `countVarRewrite` and the `layoutMemo` (#3097), including the bind programs (#3098, `rowbind.go:171`). Each is keyed by a plan or AST pointer and holds only layout and binding structure. A `bindProgram` refers to no parameter map, and `reusableFor` recomputes the resolution before any reuse (`rowbind.go:224`). A placeholder is an ordinary `*ast.Parameter` from the plan's point of view, so these memos are already correct for it, in the same way they are correct for user parameters that vary between executions. Extraction adds no new kind of shared state.
* **`planBuildGroup`** collapses concurrent compilations per key. It keys on the stripped text. The fallback compilation of a raw text goes through the same group under the raw key.
* **Hit-ratio accounting.** A `literalSensitive` shape costs two lookups: the marker, then the raw text. `planCache.lookup` probes without counting, and `parseAndAnalyseContext` records exactly one hit or miss per statement: the outcome of the lookup that finally serves it.
* **Test seam.** The unexported `Engine.literalExtractionOff` turns extraction off, so the differential tests can compare the two modes. No exported API changed.

## 5. Isolation and concurrency

* **A shared entry stays read-only.** No field of a published entry is written because of extraction. `literalSensitive` is set before `loadOrStoreAt` publishes the entry, and it is never written again. Its happens-before edge is the shard mutex, the same one that covers the other eager fields.
* **Extracted values are owned by the execution.** The scanner returns a fresh list for each call, and `mergeAutoParams` builds a fresh map. Neither is stored on the entry or in any memo. Two concurrent executions of one entry with different literals cannot observe each other's values.
* **The scanner is a pure function with no package-level mutable state.** It is safe for any number of goroutines at once.
* **No new lock, goroutine or unbounded structure.** Markers are ordinary entries, bounded by the cache capacity and evicted by S3-FIFO.
* **Transaction isolation is unaffected.** Extraction changes which text is compiled, not which snapshot an execution reads.

## 6. Costs and risks

**Costs.**
* The fast reject now requires no quote **and** no digit. Every statement that contains a digit, including a fully parameterised one with `LIMIT 10`, pays the scan on every execution, **hit or miss**. The scan was measured at about 330 ns on the point lookup (`strip.go`). The hit arm in `docs/benchmarks/plan-cache-literal-extraction-2026-12-03.md` reports the cost.
* A miss on a new shape adds one AST walk for the gate, which is linear in the AST and small compared with the 15 µs parse.

**Risks, and the TCK scenarios most exposed.**
* **Variable-length bounds:** Match4 and Match5, Path2 and Path3. If S6 is wrong, every scenario with `*m..n` fails to parse on the stripped text. The gate falls back to raw, so a mistake costs speed, not results.
* **Quantifier predicates with integers:** Quantifier1–12 (Quantifier11 has 26 matching lines). They are aliased today, but S3 depends on the gate checking aliases.
* **Comparison and IN in WHERE:** MatchWhere1, 2, 4 and 6; WithWhere2, 4 and 6; Comparison1 and 3; ExistentialSubquery2; Pattern1.
* **MERGE, CREATE and SET scenarios:** Create1 [7]–[12], Create2 [13]–[17], Merge1 [4]–[17], Merge5 [2]–[8] and [29], Merge6–Merge9, Set1 and Set6 run on extracted literals.
* **Error message, position and EXPLAIN text.** A runtime error message, a position, or EXPLAIN output that renders an expression shows ``$`  auto_i0` `` instead of the literal. This already happens for strings today. Neo4j shows its auto-parameter names in the same way. See decision D7.

**Proving AC2 (result-identical).** The proof is a differential with extraction on and off, under the plan in §8. The engine gets an **unexported** test seam that disables extraction. No exported API changes.

## 7. Prior art (insight only; Neo4j is GPLv3 and Memgraph is BSL 1.1, so no code is copied)

**Neo4j, tag `2026.10.1`, commit `2994b43b`.**
* **What it extracts.** `community/cypher/front-end/rewriting/…/rewriters/literalReplacement.scala` runs on the **AST**, after the parse. It replaces string, integer and double literals, and lists made only of literals, with `AutoExtractedParameter`s named `  AUTOSTRING<n>`, `  AUTOINT<n>`, `  AUTODOUBLE<n>` and `  AUTOLIST<n>` (`:113`, `:122`, `:128`, `:142`). The leading double space is the same trick GoGraph uses.
* **What it never extracts.** It skips `Limit` and `Skip` subtrees, the graph-pattern quantifiers and `CountedSelector` (`:96`–`:99`), the subscript `ContainerIndex(_, StringLiteral)` (`:105`), and `CommaSeparatedNames` (`:147`). It extracts nothing from booleans or `null`.
* **How it keys the cache.** `cache/CypherQueryCaches.scala` keys the AST cache on the raw pre-parsed text plus the parameter types (`:225`–`:243`). It keys the logical-plan cache on the **normalised statement** plus a `ParameterTypeMap` that includes the auto-parameters' types (`:255`–`:272`). Neo4j therefore still parses every distinct text and saves only planning.
* **How it keeps column names.** `NormalizeWithAndReturnClauses.scala:210`–`:220` aliases every unaliased return item from its text **before** extraction, so the alias becomes part of the key.
* **What GoGraph takes from it:** the clause allowlist; the suppression of SKIP/LIMIT, quantifiers and string subscripts; types in the key; and naming columns before extraction (S3).

**Memgraph, `master` at commit `45c19a71` (2026-12-03).**
* **How it strips.** `src/query/frontend/stripped.cpp` is a hand-written **text** tokenizer that runs before the parse. Each string, integer and real becomes a fixed placeholder: `"a"`, `0` and `0.0` (`stripped.hpp:24`–`:26`; `stripped.cpp:191`–`:198`). The type is therefore part of the stripped text. `NULL` is never stripped. `true`/`false` keep their spelling in the key while their values are recorded (`:179`–`:185`).
* **How it keys the cache.** The key is a `HashedString` compared on both the hash and the full text (`stripped.hpp:28`–`:42`).
* **How it keeps column names.** Unaliased `RETURN` items are captured from the **original** tokens into `named_exprs_` (`stripped.cpp:286`–`:295`), outside the key.
* **How it handles syntax positions.** The visitor reads a placeholder back from the literal table where the grammar needs a constant: `AtTokenPosition` at `ast/cypher_main_visitor.cpp:3214` and `:3841`. Variable-length bounds and `LIMIT` are expressions in its grammar (`:3121`, `:3657`), so stripping them is legal there, but not in GoGraph (S5, S6).
* **What GoGraph takes from it:** a text-level pass, so the parse is skipped; kind-specific placeholders; and full-text key comparison. **What GoGraph rejects:** stripping without conditions. GoGraph's analyser has compile-time checks on literal kind (S8–S10) that Memgraph's has not, and TCK Boolean1–4 and ReturnSkipLimit1–2 require them.

## 8. Test plan for AC2–AC4

All tests are targeted, under the standing user rule. **AC5 ("`make ci` green") is replaced by these targeted tests.** `make ci`, the full TCK (`go test ./cypher/tck/...`, baseline 3897) and the crash battery run only when the user asks for them. The coordinator will ask the user whether to run the TCK gate for AC2.

**AC2: result-identical.**
1. **Scanner unit table** (`cypher/parser`). Each numeric form, sign, `*m..n`, `{m,n}`, comments, backticks, strings that contain digits, and the reserved-prefix guard (§1.3). For each case it asserts the expected stripped text and value list.
2. **Value-identity fuzz** (`FuzzStripLiteralsValueIdentity`). For every extracted integer, the value must equal the `IntLiteral.Value` the parser produces from the raw text at the same span.
3. **TCK-corpus differential** (`cypher`). Every query text in `cypher/tck/features` is run twice on identically seeded graphs, once with extraction on and once off. The test compares:
   * the column names, in order;
   * the rows as a multiset, or in sequence under ORDER BY;
   * the error class and phase.
   Implemented as `TestLiteralExtraction_DifferentialTCKCorpus` (`cypher/literal_extraction_diff_2399_test.go`). Each query runs on a fresh pair of engines seeded with the same graph. Map values are rendered with sorted keys, because Go map iteration order is not stable. The error is compared by class, because a message may render a placeholder (D7). Statements that read a clock or a random source are excluded.
4. **Randomised-literal differential.** Templates cover each admitted position (A1–A3), each suppressed position S3–S15, and the five defect-1 queries. They are filled with random integers (including `0`, `MaxInt64` and the overflow neighbours) and random strings (with quotes, escapes and digits), then compared with extraction on and off, as in item 3.
   Implemented as `TestLiteralExtraction_DifferentialRandomLiterals`: one pair of engines, so each extraction run reuses an entry compiled for other literals.
5. **Regression tests for the three defects** (§0, §1.3): `TestLiteralExtraction_Defect1_CompileErrorsKept`, `…Defect2_ColumnNamedByItsOwnText` and `…Defect3_UserParameterWithReservedName`. Each fails on base `77051b9e` and passes after the change.

**AC3: sharing, and the key cannot serve another query.** The test asserts both the cache size and the rows, for these pairs:
* `{id: 1}` and `{id: 2}`: **one** entry, each returning its own row.
* `{id: 1}` and `{id: '1'}`: two entries.
* `{id: 1}` and `{name: 1}`: two entries.
* `*1..2` and `*1..3`: two entries, both through the raw text.
* `RETURN any(… WHERE x = 1)` and `… = 2`: two raw-keyed entries, each named after its own text.
* `WHERE NOT 1` (`literalSensitive`): a compile-time error.

A plan-cache entry-count assertion fixes the one-entry property, so a regression to raw keying fails the test (technical requirements of #2399). The tests are `TestLiteralExtraction_SharesOneEntry`, `…SemanticDifferenceGetsItsOwnEntry`, `…KeyNeverServesAnotherQuery`, `…RefusedShapeIsDecidedOnce`, `…CompileErrorMarker` and `TestPlanCacheLiteralMissArmSharesOneEntry` (`cypher/literal_extraction_2399_test.go`). Two older tests pinned raw keying and were updated to the new contract: `TestPlanCache_LiteralVariants_EachOccupiesOwnSlot` became `TestPlanCache_LiteralVariants_ShareOneEntry`, and `TestPlanCache_DifferentQueryText_SeparateEntries` now differs in the property compared.

**AC4: re-measure.** The old miss arm made its 2048 texts distinct with a trailing comment, which stays part of the key under extraction. It is kept as `BenchmarkPlanCacheMiss_InlinedLiteralComment`, a genuine miss in every build. `BenchmarkPlanCacheMiss_InlinedLiteral` now varies only hoistable literals (`{id: i%64} … WHERE n.id <> 64+i`). The bench file uses only the public API. The identical file is compiled into a base build extracted from `77051b9e` (`git archive`, outside the repository), and the two binaries run interleaved. `TestPlanCacheLiteralArmsAreValid` asserts the raw-text premise, more than 1024 distinct texts with identical rows. `TestPlanCacheLiteralMissArmSharesOneEntry` asserts that the arm shares one entry with extraction on. Results: `docs/benchmarks/plan-cache-literal-extraction-2026-12-03.md`.

The hit arm is reported to quantify the scanner's per-statement cost (§6). This work is CPU-bound and creates no data files, so the RAM drive has no effect on it.

## 9. Decisions (agreed 2026-12-03: D1–D7 all option a)

* **D1. Mechanism.**
  * a) Scanner plus AST whitelist gate plus `literalSensitive` marker (this document).
  * b) Scanner only, extended with token-adjacency blacklists.
  * c) Neo4j-style AST extraction after the parse.

  **Recommended: a).** Option b) cannot see operator precedence and already lets defects 1 and 2 through. Option c) keeps the 15 µs parse, which is the cost being removed.
* **D2. Scope of fixing defects 1–3.**
  * a) Fix them in #2399: the same gate fixes the existing string hoisting, and regression tests are added.
  * b) File a separate task.

  **Recommended: a).** They are faults of the same pass, and the gate fixes them without extra code.
* **D3. Literal kinds extracted.**
  * a) Strings plus plain decimal integers.
  * b) a) plus common-notation floats (`d+.d+`).
  * c) Every numeric form.

  **2026-12-03: a).** **Since 2026-12-31: b)** (rmp #4248). The lexer reads `1.5` as one `FLOAT` token, without its sign, since #4109, so the reinterpretation that spoke against b) is gone, and the parser and the scanner convert it with the same call. c) stays rejected: the other forms own the overflow errors, and generated keys do not use them.
* **D4. Admitted positions.**
  * a) A1–A3.
  * b) a) plus arithmetic operands.
  * c) b) plus the arguments of temporal constructors.

  **Recommended: a).** It covers equality, range and `IN` lookups, which are the generated-key workload. More positions can be added later, each with its own grounding.
* **D5. Clause scope.**
  * a) `MATCH` / `OPTIONAL MATCH` / `WHERE`, as today.
  * b) Also the property values of `CREATE` / `MERGE` / `SET`.

  **2026-12-03: a).** The write path distinguishes literal maps in at least eight sites (S4), and needed its own design; #2412 regressed in exactly this area. **Since 2026-12-31: b)** (rmp #4248), with the design in §11. Rejected: numbers only (D3, D6) without the write clauses, which leaves the statements that cost most; and no change, which leaves the rewrite to every caller.
* **D6. Negative numbers.**
  * a) Do not extract a number preceded by `-`.
  * b) Fold the sign into the extracted value.

  **2026-12-03: a).** **Since 2026-12-31: b)** (rmp #4248). The parser joins the sign to the number, so the scanner does the same where the sign cannot be an operator (§1.1). `{k: 5}` and `{k: -5}` have one key: both are integers, and the value alone decides (§3.2).
* **D7. EXPLAIN and error text.**
  * a) Accept that placeholders appear there, as for strings today and as in Neo4j.
  * b) Render the values back into the text.

  **Recommended: a).** b) would need a map from placeholders back to the user's text through every renderer, and no TCK scenario observes this text. One text is an exception since rmp #4248: the error of a property map in `CREATE` and `MERGE` prints the map, and `propMapTextAsWritten` (`exec/prop_map.go`) prints it with the literals.

## 10. Implementation refinements (2026-12-03)

The implementation follows §1–§8. The points below refine the proposal; each one was found by a test, not by inspection.

* **Scanner adjacency rules.** §1.1 lists them as built. Three were added after the value-identity fuzz and the unit table:
  * a digit run followed by `.` is left alone (`1.5` would otherwise lose its fraction);
  * a digit run after a `:` outside a map brace is left alone (`1:0` names the label `0`);
  * `+` and `*` join `-` as preceding bytes that suppress extraction, so `+5` and the `*` of a variable-length pattern never reach the gate.
* **Where the scanner is wider than the gate.** The scanner opens a region at every `WHERE`, including a quantifier's `WHERE` inside a `RETURN`. It therefore rewrites literals there. The gate then refuses any placeholder under an unaliased projection item (S3), so such a statement is keyed on its raw text, and its column is named after the text as written.
* **Marker without a plan.** When the rewritten text does not compile, the marker stores `compileErr` and no plan. A caller whose own query text equals that rewritten text gets the same error back, so the marker remains the compilation of its key.
* **`StripLiterals` structure.** The scan lives in an unexported `stripScanner` type, with one method per token class. The bracket stack is a fixed 64-entry array; a statement nested deeper is not rewritten. A query with no quote and no digit is rejected without allocating.
* **Counting.** `planCache.lookup` probes without counting. `parseAndAnalyseContext` records exactly one hit or miss per statement.
* **Differential exclusions.** The TCK-corpus differential excludes `keys()`, along with clock and random reads, because `keys()` returns map keys in Go map iteration order on both engines. Maps in results are compared with their keys sorted.

## 11. Writing statements, negative numbers and floats (rmp #4248, 2026-12-31)

**Problem.** A writing statement that carries its values in the text was compiled for every new value. Measured on one series without a spread (`CREATE (:T {k: 5})`): 6.5 µs for the same text and 17.7 µs for a new value; `MERGE (n:N {k: 5}) SET n.v = 5`: 5.1 and 24.3 µs; `WHERE n.k = -5`: 2.6 and 31.9 µs; `WHERE n.k = 1.5`: 2.0 and 30.1 µs. Every new text also took a place of the plan cache.

**What #2412 broke, and what holds it now.** Its first version hoisted everywhere but in projections and broke five TCK scenarios: the procedure argument of Call2, and the map of `SET r += {…}`. Neither position is admitted (S4). The scanner takes only a whole value directly in the map of a pattern or on the right of `n.p =`, and the gate proves the position on the AST.

**Why the value alone decides in these places.**

| Place | Grammar and TCK | Path of a literal | Path of the parameter |
|---|---|---|---|
| Map of `CREATE` | `createSt : CREATE pattern`, `properties : mapLit \| parameter`, `mapPair : name COLON expression`: a parameter is an `expression` as a literal is. Create1 [7]–[12], Create2 [13]–[17] | `propMapDeferred` decodes it when the operator is built | `propMapWithParams` binds it when the operator is built, before the first row |
| Map of `MERGE` | `mergeSt : MERGE patternPart mergeAction*`, the same `properties`. Merge1 [4]–[12], Merge5 [5]–[8]. Merge1 [16] and Merge5 [27] refuse a parameter for the whole map only | the same, for the search and for the write; `MergeIndexProber` gets the values | the same values, from the same call |
| `SET n.p = …` | `setItem : atom (DOT name \| …)+ ASSIGN expression`. Set1 [1]–[11] | the per-row evaluator of `SetProperty` evaluates the literal | it evaluates the parameter |

* **Null** is never extracted, so `MergeReadOwnWrites` (Merge1 [17], Merge5 [29]) and the absent property of `CREATE` (Create1 [11], Create2 [17]) are decided on the literal, as before.
* **The plan has the shape of the literal's.** `allMapValuesLiteral` counts a placeholder that is a whole value as a literal. A `CREATE` or `MERGE` of constants therefore has no evaluator that computes them again for each row. Inside a list a placeholder does not count, because a list is decoded from its printed text; the gate refuses it there too.
* **Constraints** see the stored value. `checkParamTypesCached` skips placeholders, so a value of the wrong type fails in the write, with the error and in the phase of the literal, and not in the check of the parameters.
* **Errors keep their text.** Semantic errors show places, so such a statement is keyed on its raw text (§1.1). An error of a property map prints the map: `propMapTextAsWritten` prints the literals. A map with a value that is no property however it is computed is refused by the gate, because the error comes before the parameters are bound.
* **Seeks.** A negative literal is an `IntLiteral` or `FloatLiteral` with a negative value, never a unary minus over a literal. Every site that takes a constant (`numericOperand`, `astLiteralToValue`, `columnarConstValue`, `intOperand`, `foldableKeyExpr`) resolves a parameter to the same `expr.IntegerValue` or `expr.FloatValue`. Only `integerLiteralValue` (`expr/eval.go`, the bounded `COUNT`) takes literals alone, and A2 leaves its operand in the text or refuses the shape.

**Costs.** A statement of `CREATE`, `MERGE` or `SET` that repeats the same text pays the rewrite and a map of the values for each execution. A script that creates many elements in one statement has one parameter for each value.

**Tests.** `TestWritingLiteralsChangeNoResult_4248` compares results, errors and the graph with extraction on and off, over random values and with a unique and a typed property; `TestWritingLiteralsKeepTheirErrors_4248` compares the text of the errors; `TestSignedAndFloatLiteralsUseTheIndex_4248` compares the seeks; `TestPlanCache_WritingLiterals_MissOnce_4248` counts one miss for each shape. The scanner and the gate have their tables and the fuzz target of §8, extended.
