# Agent Workflow

How work is planned, delegated, executed, recorded, and committed in this
repository. [`CLAUDE.md`](../CLAUDE.md) states the rules; this document gives
their procedure.

## Execution sequence

A **unit of work** is one task, or a batch of tasks of similar scope carried as one.
For each unit, through the `roadmap-manager` skill:

1. If a task is in progress (`DOING` or `TESTING`), read its log and continue it.
2. Take the next task of the open sprint, and the open tasks substantially close to
   it functionally or technically; batch them.
3. Read every task in the unit — objective, requirements, acceptance criteria,
   **comment log** — and its sprint's title, description, and log. Read the code
   involved to gauge scope and impact.
4. Choose the single specialist that fits the whole unit, or do the work directly
   when [`CLAUDE.md` § Delegation](../CLAUDE.md#delegation) allows.
5. Run `PLANNING → IMPLEMENTATION → TESTS` over the unit until every acceptance
   criterion of every task is met.
6. Commit through `gitflow` (see [Commits](#commits)).
7. Close each task with its closing commit hash and a one-paragraph summary; write a
   sprint `PROGRESS` comment.

**Sequencing.** One unit at a time, one sprint at a time. A batch is one unit, not
overlapping work. Plan the full set of sub-agents a unit needs, then run them in
series.

**Planning a new scope.** Before writing code, decide whether several phases are
needed, each a standalone deliverable. Define the sprints and their objectives
first, then the tasks sprint by sprint. Each task records its objective,
functional requirements, technical requirements, and acceptance criteria, with the
full development context (current code, target, decisions, prior art, interfaces).
Sequence foundational, highest-leverage, and unblocking tasks first. One task per
distinct objective; split a task only when it cannot be done in one pass.

## Sub-agents

### Choosing the specialist

Match the specialist to the work from two mandatory sources:

* **The task**: title, fields, and above all its comment log. The comments may
  record that the fields are obsolete.
* **The sprint**: title, description, and log, which state the macro objective the
  task serves.

For a batch, read every task and choose one specialist for the whole batch. If none
fits, split the batch.

### The brief

Every brief that launches a sub-agent states:

* the objective, the scope, what is out of scope, and what was already ruled out;
* the task and sprint context (fields, logs, sprint purpose);
* the roadmap (`gograph`) and the task id the agent reports on;
* that the agent records its progress as task comments **through the
  `roadmap-manager` skill**, at the moment each event happens, using the type whose
  meaning fits (table below);
* that the agent writes comments only: no status transition, no task creation, no
  sprint comment;
* when two authorised agents run in parallel and could touch the same files, which
  files each owns.

### Verification

A specialist's report is a claim. The coordinator checks it against independent
evidence (diff, test output, measurement) before relaying or closing.

## The `rmp` work log

Written at the moment of the event, on the task it belongs to, or on the sprint
when it governs the sprint.

| Type | Applies to | Write it when… | Its body states |
|---|---|---|---|
| `HYPOTHESIS` | task | a proposition is about to be tested | the proposition, and what would confirm or refute it |
| `TEST` | task | a test, benchmark, or verification ran | the exact command or procedure, and its result |
| `FINDING` | task, sprint | something was observed, measured, attributed, or refuted | the fact, with its evidence |
| `DECISION` | task, sprint | a choice was made between options | the choice, its reasoning, and the options rejected |
| `PROGRESS` | task, sprint | the work advanced materially | what is done, and what remains |
| `UPDATE` | task, sprint | a task's or sprint's definition changed | why it changed |
| `NOTE` | task | context worth keeping fits no other type | the context, and why it matters |

* **Sprint comments** are high-level: scope and sequencing decisions, batching,
  user decisions, carry-over, gate results, progress. Never a task's technical
  detail.
* **Task comments** record what the work on that task discovered, tried, measured,
  and decided.
* **The coordinator** writes its own entries at its own events: a user decision, a
  verification it ran, a gate result, a batching choice.
* **Closing bar.** A task closes only when its log holds a `DECISION` for every
  non-obvious choice, a `TEST` for the verification of its acceptance criteria, a
  `FINDING` for every discovery a later reader needs, and an `UPDATE` for every
  change to its definition. The closing record names what was run and what was left
  unverified.
* **Read before acting:** before resuming, investigating, editing, or closing a
  task, and before reporting on a sprint.
* Work synergy and convergence are ways of working, never recorded as tasks.

## Git execution

* Every git write runs through the `gitflow` skill, which decides which operation
  the branching model requires (sprint branches, task commits, releases, hotfixes,
  merges).
* Every `git` command, reads included, is one invocation per command execution:
  never chained with `&&`, `||`, `;`, a pipeline, command substitution, or a loop,
  and never combined with another `git` command. Bounding the command's own output
  (`git log --oneline | head -20`) is the one allowed shaping. This overrides the
  general advice to group tool calls.
* Check the index (`git diff --cached --name-only`) before every commit.

### Commits

* Conventional-commit format, created for the unit of work before the next unit
  starts.
* One commit per task when the changes separate cleanly by file. When the tasks'
  changes interleave in a file, one commit for the batch whose footer names every
  task (`Refs #<id>, #<id>`); that hash closes each of them. Never split a hunk to
  manufacture per-task commits.
* Record only hashes read with `git rev-parse HEAD`.
* Commits are pushed after their targeted validation; no full gate is needed for a
  push.

## Work synergy

* Join work that is functionally or technically close into one effort: one
  analysis, one code pass, one documentation pass, one test pass. Tasks stay
  separate in `rmp`; only the effort is joined.
* Aggregate only when quality stays equal or better.
* Synergy never widens a task, never starts unrequested work, and never delivers
  any part partially.

## Token economy in practice

The rule is in [`CLAUDE.md` § Token economy](../CLAUDE.md#token-economy): the cheap
route is taken only when its result is identical.

* **Local CLI first:** `git log/show/diff/blame` instead of a web interface; `gh`
  instead of GitHub pages; `go doc`, `--help`, and `man` instead of web searches;
  local filtering (`jq`, `sort`, `wc`, a text search tool) instead of pulling whole
  data sets into context.
* **External sources:** clone a repository (`git clone --depth 1`) to read several
  files; one targeted web search rather than several generic ones.
* **This project:** precise searches instead of whole-file reads; line ranges of
  large files; wide sweeps delegated to a sub-agent that returns only the
  conclusion.
* **No repeated work:** do not re-read files, re-confirm applied edits, re-derive
  established facts, reopen user decisions, or run the same search twice
  (delegated and direct).
* **Bounded output:** `--oneline`, `--stat`, `--short`, `--name-only`, `-q`; refer
  to `path:line` instead of reproducing content; text over screenshots.
* **Model and effort** match each operation's real difficulty.
* If a cheap route turns out to return less, abandon it and redo the operation by
  the complete route.
