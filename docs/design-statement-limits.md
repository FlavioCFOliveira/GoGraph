# Statement limits

One statement, whatever its text and its parameters, ends with a result or a typed
error: it never ends the host process. This document states the bounds on recursion and
their measurements. The options are in [`cypher.md`](cypher.md#statement-size).

## Recursion

Go ends the process when a goroutine stack passes its limit (10^9 bytes on 64-bit
hosts, so 512 MiB, because a stack doubles), and `recover` cannot stop it. Every
recursion whose depth follows the statement therefore needs a bound. The parser refuses a
statement once, before anything walks what it built, and the stages after it need no
check of their own.

| Recursion | Its depth follows | Bound |
|---|---|---|
| Generated parser, its prediction and error recovery, the visitor of its tree | Brackets, `CASE`; clauses, hops, chains and lists are loops of the grammar | 256 brackets, 256 `CASE`, counted before the parse |
| Lexer, normalisation, literal extraction, DDL parser | Nothing: they scan | 1 MiB of text |
| `ast.Walk`, `String`, `sema.checkExpr`, expression binding and evaluation | Levels of the syntax tree: brackets, infix operators, each `.name` and `[index]` of a chain | `MaxExpressionDepth`; 512 operators and 1,000 nested ones, fixed |
| IR passes, plan rewrites, `buildOperator`, `buildOperatorWrite`, `Init`, `Next`, `Close`, EXPLAIN and PROFILE | The plan chain: one or more operators for each clause, pattern part, relationship and updated item | `MaxStatementSteps` |
| Comparison, hashing, printing, encoding and lazy materialisation of a list or map | The nesting of the value | See below |

A value nests deeper than its text through its history:

* a clause that wraps the value of the one before it (`WITH [a] AS a`): every level a
  projection adds is one step, so a value has at most `MaxStatementSteps` levels plus
  those of a parameter or a `reduce()`;
* `reduce()`: the accumulator is checked against `expr.MaxValueDepth` (1,000) often
  enough that it passes the limit by 4,096 levels at most;
* a parameter: `BindParams` refuses more than 32 levels, and a statement refuses an
  `expr.Value` of more than `expr.MaxValueDepth` with `ErrParamNestedTooDeep`;
* a stored property: a nested list or a map cannot be stored through Cypher.

### Measurements

`TestStatementShapesKeepTheirStack` (`cypher/statement_limits_3984_test.go`) runs more
than 140 shapes of statement, one for each repeating or recursive rule of the grammar, in
the four ways of handing a statement to the engine (read, transaction, PROFILE, EXPLAIN).
The stack, both ceilings and the text are 32 times smaller than the real ones, and the
stack is halved once more.

| Limit | Default | Ceiling | Largest stack measured | At the ceiling |
|---|---|---|---|---|
| `MaxStatementSteps` | 20,000 | 30,000 | Below 8.9 KiB for each step | Below 256 MiB of 512 MiB |
| `MaxExpressionDepth` | 2,000 | 10,000 | Below 26 KiB for each level | Below 256 MiB of 512 MiB |

The rows are upper bounds: no shape filled the 8 MiB stack at 937 steps or 312 levels.
The highest value observed is 16.3 KiB for a clause of two steps (`MERGE ()`).

A host that lowers `debug.SetMaxStack`, or runs on 32 bits, where the limit is 128 MiB,
must lower the options in proportion.

### Walks

A walk visits every part of a statement once. A parsed query has its `WITH` clauses in two
lists, `ReadingClauses` and `With`; a walk that follows both visits them twice, and those of
subqueries inside one another 2^depth times. `ast.Walk` follows them once, and a walk of its
own takes `ReadingClauses` and `SingleQuery.OtherWith` (rmp #4046).
`TestNestedConstructsAreCompiledOnce` counts the objects a compilation allocates for every
construct that nests, around itself and around the others, valid and with an error inside.

The lexer looks at the context every 4,096 tokens, the visitor every 1,024 nodes, and the
compilation between its passes, each of which takes milliseconds for the longest text.

### Options rejected

* **A counter in every recursive function** (PostgreSQL's `check_stack_depth`). There are
  more than a hundred of them, a new one would have no check, and Go does not tell how
  much stack is left.
* **Recovering from the overflow** (Neo4j reports the JVM's `StackOverflowError` as the
  error of the statement). Go has no such error.
* **Building and running long plans without recursion.** The operators pull from each
  other, so their chain is the stack; a change of the execution model is out of
  proportion with a limit of 20,000 steps.
* **A limit in bytes of text only.** 1 MiB holds 149,000 clauses, and a useful list of
  values has the same length as a hostile chain.
* **Counting tokens before the parse.** It cannot tell a comma of a list from a comma of
  a pattern without a grammar.

## Memory of a parse

The token stream, the parse tree and the AST are alive together when the tree has been
walked. Bytes held, with 1,000 repetitions of each part (`TestParseMemoryEstimate`):

| Part that repeats | Tokens | Token stream | Parse tree | AST | For each byte of text |
|---|---|---|---|---|---|
| `,1` in a list | 2 | 240 | 2,274 | 57 | 1,277 |
| `,1` in `RETURN` | 2 | 240 | 2,413 | 127 | 1,386 |
| `[0]` of a chain | 3 | 357 | 2,323 | 109 | 924 |
| `.a` of a chain | 2 | 240 | 403 | 81 | 359 |
| `a:1,` in a map | 4 | 480 | 2,813 | 98 | 847 |
| `-->()` | 5 | 580 | 693 | 216 | 297 |
| `MATCH (a) ` | 6 | 720 | 1,220 | 352 | 229 |
| `/**/` | 1 | 129 | 4 | 12 | 36 |
| one byte of a long string | 0 | | | | 30 |

An expression opens 15 rules down to its atom, some 150 bytes each, so a token that can
begin one costs 2,560 bytes and any other from 96 to 640, plus 136 for the token itself.
`tokenMeter` (`cypher/parser/parse_memory.go`) adds them up over the tokens of the lexer,
which it reads once more and does not keep. The estimate is at least what is held for
every repeating rule of the grammar and for the statements of the TCK; it is 1.1 to 1.3
times that for lists and items, about twice over the statements of the TCK, and up to 5 times for
labels, names and types. For a text with an error the estimate is that of the whole text, while the
parse stops at the error.

The engine reserves the estimate in the pool of the statements in one step
(`cypher/parse_memory.go`), and holds nothing of the pool while it waits. The reservation
covers the semantic analysis and the plan too, whose memory is below the tree's, and
ends before the statement is admitted to run.

Options rejected:

* **Two reservations**, one for the tokens and one for the tree. Two parses that each hold
  the first and wait for the second stop each other until both give up.
* **An estimate from the length of the text alone.** It would charge a string of 1 MiB as a
  list of 1 MiB, 40 times what it holds.
* **A scan of the bytes instead of the lexer.** It is faster, and it is a second reading of
  the grammar of tokens, which has disagreed with the lexer before.
* **Counting every statement.** A short text would touch the pool at every compilation, for
  at most 3 MiB.

## Memory of the grammar

The generated parser keeps a state for every set of grammar positions a prediction reached,
with the rules open around them, in tables all parses of the process share. The runtime
never drops one. Live heap left behind, with tables that nothing replaces:

| Statements | Number | States | Heap, MB |
|---|---|---|---|
| All of the TCK | 3,897 | 2,473 | 13 |
| Those of the examples | 83 | 901 | 4 |
| Generated, valid (`cyphergen`, Full) | 40,000 | 52,977 | 357 |
| Up to 12 random nestings, 50 bytes | 40,000 | 312,463 | 2,290 |
| Up to 60 random nestings | 1,000 | 312,028 | 2,304 |

`cypher/parser/prediction.go` gives the parsers tables of their own and replaces them once
they hold 8,192 states, three times what the TCK needs. A state counts 16 KiB, which makes
128 MiB; 5 to 8 KB is usual, and the worst mix of nestings found takes 11 KB. The states are
counted every 512 operations on tokens, under the lock the runtime adds them with, so the
tables pass the limit by less than 512 states for each parse that runs. A long prediction,
and a parse that runs while new tables are made, end with the old ones.

New tables read ten ordinary statements before they are used, which takes some 25 ms of one
parse. The first statements after a change take two to eight times as long as usual, and
about half of what they take with empty tables. One client that sends 60 random nestings
without a pause forces a change about every second, and the statements of another take 150 µs
to parse instead of 30, on two processors. Without a limit they take 70 to 110, because such
a client keeps the locks of the grammar busy in any case. Plans in the cache are not parsed.
The tables of the lexer level off, at 268 states.

Options rejected:

* **Charging the statement.** The tables outlive it.
* **Emptying them after a number of statements.** It would also hit a server that repeats
  the same ones.
* **A lower limit of nesting.** It only slows the growth: with 4 nestings there are still
  40,000 states after a million statements.
* **A change of the generated code.** The interpreter of a parser is a field its user can set.

## Time of a parse

Some decisions of the grammar read ahead: the alternatives of `atom` to the end of a bracket,
to tell a comprehension from a list or a pattern from an expression, and the parts of a query
to the end of a clause. Brackets inside one another are read again at each level, and below a
few levels nearly every place is a new state of some 60 to 400 µs. A statement of 1,717 bytes
took 6.5 s of processor time.

* **The first stage predicts without the rules around the decision (SLL).** Full prediction
  keeps nothing of what it computes; 120 comprehensions around one another took 2,214 ms with
  it and take 75 ms without. A statement the first stage refuses is read again with full
  prediction. The trees and the errors are the same for the TCK, the documentation, generated
  statements, random nestings and damaged statements.
* **A statement is refused when it reads ahead more than 6,000 different places, and one more
  for each 8 tokens it has, more than 4 brackets below the start of their prediction**
  (`maxDeepAhead`, `cypher/parser/prediction.go`). A place is the decision, the brackets open
  since it began, each with the tokens before it, and the tokens since the last comma, `AND`,
  `OR`, `XOR` or `+`. At a place the parser has been to, it finds a state it knows, which costs
  some 2 to 7 µs: so 300 documents in one list count as one. The count depends on the text
  alone, never on what the tables hold. Spaces, comments, `EXPLAIN` or `PROFILE` and the `$` of
  a parameter are not counted, so every entry of the engine accepts the same statements.
* **An error at the end of a long statement is still reported.** Full prediction remembers
  nothing, so all tokens it reads deep ahead count. A statement that reaches the limit there is
  read once more with the prediction of the first stage, for its error.

The share of the limit that statements need, in the first stage:

| Statements | Number | None | 99.9 % | Most |
|---|---|---|---|---|
| TCK | 3,880 | 3,867 | 0.1 % | 0.3 % |
| Documentation, examples, benchmarks, commands | 368 | 368 | 0 | 0 |
| Generated (`cyphergen`), Fragment | 25,000 | 25,000 | 0 | 0 |
| Generated, Full | 66,666 | 66,433 | 0.3 % | 0.8 % |
| Generated, Adversarial | 8,333 | 7,410 | 2.9 % | 3.8 % |

`builderShapes` (`cypher/parser/builder_shapes_test.go`) has statements of the forms that
drivers, object mappers and query builders write. The most any of them needs is 63 %: 250
conditions in `((((a) AND b) AND c) …`, near the 256 brackets a text may nest. That form needs
16 places for each level, and `(a AND (b OR (…` 32 for each pair, so neither reaches the limit.
Of 52 kinds of bracket, each repeated inside itself, 50 nest as deep as the 256 brackets
allow, and 2 subqueries to 163 levels. What does reach the limit is a subquery with clauses of
its own at each level: `EXISTS { MATCH … WHERE … AND EXISTS {` at 84 levels, and `CALL` around
a `MATCH` with an `EXISTS` in its `WHERE`, the form of the GraphQL library, at 21.

The worst text found takes **2.5 s of processor time** with new tables: 1,550 bytes, a mixed
nesting, refused. The search ran for 15 minutes over 1,262 texts of 52 kinds of brackets, valid
and broken, and went on from the worst ones; it is no proof of a bound. Texts of 10 to 100 KB
took at most 1.6 s. A list of 500,000 numbers takes 3.3 s, which is the time of its length.
The parse looks at its context every 8 operations on tokens, and at each token read deep
ahead, so a deadline ends it.

Should the limit follow the time a text costs, and not be one number? The count already is an
estimate of that time, and it depends on the text alone: known states cost next to nothing and
do not count, and new ones cost about the same each. The part in proportion to the length is
there as well. It stays at one place for 8 tokens, because a place costs some 50 times what
reading a token does: with one place for each token, 1 MiB of hostile text could take minutes.

Options rejected:

* **A limit of time.** The same statement would be accepted on one host and refused on another.
* **A limit of the tokens read ahead**, which this was, at 1,200. It refused ordinary
  statements: a list of 12 documents nested 5 deep, or 86 conditions in nested brackets.
* **Counting the states that are new in the tables.** It would depend on what was parsed before.
* **Deciding `atom` from the tokens, without prediction.** It removes the cause, but it is a
  second reading of the grammar inside the generated parser.

## Memory of the columns of `*`

A `*` stands for every variable in scope, and the translation writes them out: n clauses
over m variables make n × m columns, a product that no limit on the text bounds. Two
things keep it small. A `WITH *` over a projection, or over its `WHERE`, `ORDER BY`, `SKIP`,
`LIMIT` or `DISTINCT`, is left out of the plan (`starIsWhole`, `cypher/ir/scope.go`). Every
other `*` reports its columns before it writes them (`translator.writeOut`), at 768 bytes
each; the translation allocates 580 to 1,050 bytes for each. `parseMemory.columns`
(`cypher/parse_memory.go`) refuses them above the limit.

`TestNoListMakesAProduct` runs every construct that carries a list, and pairs of them, at
one length and at twice of it, and fails when the memory grows with the square.

## Memory of a plan

An operator keeps the row it emits until the next one, and a row has a column for every
variable bound before it: n clauses hold n²/2 columns of 16 bytes for each row an
operator keeps. A scan keeps a node cursor (56 KiB) and a hop a relationship cursor
(112 KiB), with their page buffers. `planMemory` (`cypher/plan_memory.go`) adds this up
over the logical plan, once, when the plan enters the cache, so an execution pays one
comparison. The limit applies before the physical plan is built.

The estimate against the bytes allocated by a run over a graph of one node, 3,000 clauses:

| Clause | Estimate, MiB | Allocated, MiB |
|---|---|---|
| `MATCH ()` | 307 | 362 |
| `OPTIONAL MATCH ()` | 448 | 511 |
| `MATCH (a)-[r]->(b)` | 1,158 | 960 |
| `CREATE ()` | 72 | 77 |
| `MERGE (:Q {a: 1})` | 281 | 352 |
| `MERGE (a)-[:R]->()` | 418 | 445 |
| `CALL { RETURN 1 AS a }` | 149 | 156 |

A clause whose input has no rows is estimated as if it had, so a plan can be refused that
would have used less.

Options rejected:

* **One row shared by the chain**, each operator writing its columns behind those of its
  input. It makes the memory linear, but every operator that keeps or forwards a row must
  then know who owns the spare columns; an error there is wrong data, not a refusal.
* **Leaving out columns nothing reads** (`()` binds an anonymous variable). It helps only
  statements without names, and changes the column layout every operator relies on.
* **Charging each operator as it runs.** The memory is taken by the time the last one
  asks, and a chunk of the accounting (256 KiB for each operator) is larger than what
  most of them hold.
* **An option of its own.** It is memory of the statement, which has one.

## Memory of an expression

`cypher/expr/evalmem.go` counts what one evaluation holds: bytes of strings, and list
elements at 24 bytes. A function is charged before it is called, from its name and
arguments, because its signature has no place for a context and its result is what must
not be allocated. Beyond 256 KiB the evaluation draws from the account of its statement,
or from one of its own when the plan of the statement retains nothing.

The loops of a comprehension, a quantifier and `reduce()` give back what an iteration
built and did not keep. Without that, `reduce(s = '', x IN list | s + x)` counts the
square of its result.

Options rejected:

* **Charging the result after the call.** The memory is taken by then, and `split` over a
  string of 256 MiB takes 4 GiB in one call.
* **A context argument for functions.** It breaks `expr.BuiltinFn`, which hosts implement.
  A function of the host is not estimated; the elements of a list it returns count.
* **Accounting every statement.** An index lookup would pay the admission for a check that
  only large values need.

## Time of an expression

`expr.Work` counts elements visited, and strings at 16 bytes a unit, in one counter that
every loop of an evaluation shares, and looks at the context each 16,384 units. The
former rule, a look each 4,096 iterations of one loop, never came with a list of 4,095
elements whose predicate read a million.

The comparison of two values has no error to return, and a comparator of a sort cannot
have one. `Work` is therefore sticky: once the context is done every call returns at once
with a meaningless result, and the caller asks for the error at the end.

A list can hold itself twice, so the work to read a value is not bounded by its memory.
The size of a list or map is counted when it becomes an element of another
(`evalCallState.admit`), with the same counter. Its readers outside the evaluator
(hashing, ordering, encoding) then need at most the time of 20,000,000 visits for one
value, and operators look at the context for every row that has a list or map as a key.
Scalars are never counted.

Options rejected: a smaller stride (any fixed stride has an iteration that is long
enough); a goroutine for each evaluation that the caller abandons (it goes on using the
processor); a flag set by a timer (one timer for each statement, for a check that costs
as much).

## Regular expressions

Go matches in time linear in the subject, so nothing backtracks without end, and the
product of pattern and subject is what must be bounded. The pattern has a limit, checked
on its syntax tree before it is compiled, as PostgreSQL bounds the states of its
automaton (`REG_MAX_COMPILE_SPACE`). The subject has none: the limit that suits a pattern
of ten instructions refuses nothing with one of ten thousand. A match of more than 2^19
steps reads the subject through a reader that ends it when the context is done.

The state of a match has a slot for each group in each instruction. Groups have no use in
`=~`, so a pattern with more than eight is compiled without them.

Options rejected: refusing a long subject; splitting it, which changes what `.*` matches;
a limit on the text only, as `(?:a{30}){30}` shows; and an own engine that polls.

## Time of the compilation

The parser predicts which alternative of a rule a word begins. It caches a prediction
that needs only the next words; one that depends on the enclosing rules is repeated, and
carries a state for each of them. `CASE`, `NOT` and the quantifiers may be names too, so
each nested one was predicted by reading to the end of the outermost one. The first stage
of the parse now takes them for what the grammar uses them for, which is the alternative
the prediction prefers whenever it fits, so a statement it accepts has the same tree.
Any other statement goes to the second stage, which predicts them as before when there are
at most 32, and otherwise takes them as keywords as well: the time of a refusal is bounded
too. `TestNestedConstructsParseInLinearTime` counts the predictions for 35 constructs.

Options rejected: removing the words from `symbol`, which refuses `RETURN case` and
`MATCH (n:All)`; prediction without context for the whole parse, which rejects valid
statements; and lower limits on nesting.
