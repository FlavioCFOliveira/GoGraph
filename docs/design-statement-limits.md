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
