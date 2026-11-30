# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Purpose

GoGraph is a Go module for working with graphs: persistence, manipulation, and — above all — fast search. The API surface should stay small and ergonomic; performance is a first-class concern.

## Compliance Mandates

These four properties are non-negotiable invariants of the module. Every change — feature work, refactor, bug fix, performance tuning — must preserve them. A change that regresses any of them is not acceptable.

### 1. 100% Cypher TCK Compliant

The module is **100% compliant with the openCypher TCK** (Technology Compatibility Kit) at the execution level, as published at <https://opencypher.org/>. Every development must guarantee that the module remains 100% compatible with the openCypher specification.

- The full openCypher TCK execution suite is fully green: every scenario in `cypher/tck/features/` passes, with no `failed`, no `undefined`, and no `pending` steps.
- The regression gate in `cypher/tck/runner_test.go` (`const tckExecutionBaseline`) is set to the full scenario count. Any change that lowers the passing count fails `go test ./cypher/tck/...` — run locally, as part of `make ci` or on its own, when the user requests it — and must not be merged.
- Conformance is evidence-based: do not claim openCypher behaviour from memory. When a question arises, consult the openCypher 9 specification, the relevant TCK feature file, or the upstream openCypher reference implementation before changing behaviour.
- New features that the openCypher TCK does not cover are allowed only when they do not conflict with any TCK-covered semantics.

### 2. 100% ACID Compliant

The module guarantees the **ACID** transactional properties — **Atomicity**, **Consistency**, **Isolation**, and **Durability** — across every feature, to provide **RELIABILITY** and **INTEGRITY** of stored data.

- **Atomicity** — every transaction is all-or-nothing: either every write becomes visible together or none of them do. Partial application after a crash or error is forbidden.
- **Consistency** — every committed transaction leaves the graph in a state that satisfies every declared invariant (schema constraints, uniqueness, label/property typing, referential integrity for edges, index correctness). Reads never observe a state that violates an invariant.
- **Isolation** — concurrent transactions behave as if serialised. Readers never observe the partial writes of an in-flight transaction; writers never silently overwrite each other.
- **Durability** — once a commit acknowledgement is returned, the change survives process crash, host crash, and `kill -9`. Verified by the deterministic crash-injection battery in `internal/crashinject/` and the WAL recovery tests in `store/wal/` and `store/recovery/`.

These properties must be preserved both for the in-memory engine and for every persistence backend. Any code path that could compromise an ACID property — a non-atomic multi-step write, a read that could observe partial state, a commit that does not durably flush — must be rejected at code review and must not be merged.

### 3. EXTREME / MASSIVE Concurrent Ready

The module is **designed and prepared to operate in an exemplary manner in production environments of extreme concurrency**. Concurrency is not a capability bolted on at the edges: it is a property of the design, present from the choice of every data structure to the shape of every public API.

- **Concurrent by design, never concurrent by adaptation.** Every component is designed from the outset for simultaneous use by a massive number of goroutines. A design that works only because callers serialise access externally does not satisfy this mandate.
- **Exemplary under sustained massive load.** Under heavy, prolonged, highly concurrent load the module must remain correct, stable, and predictable: no data race, no deadlock, no goroutine or memory leak, no unbounded growth, no latency cliff, and no crash. Saturation is answered with backpressure or a typed error, never with failure.
- **Scales with the hardware.** Throughput must rise with the cores made available to it. A hot path that serialises every caller on a single global lock is a defect against this mandate, not merely a missed optimisation — use sharding, atomics, or immutable snapshots instead.
- **Every concurrency contract is explicit.** Each exported type states in its godoc whether it is safe for concurrent use, and under which operations. Silence about a type's concurrency contract is a defect.
- **Proven, never presumed.** Readiness for extreme concurrency is established by measurement — race-detector runs, leak detection, and latency and throughput measured at the concurrency levels the module publishes (1, 8, 64, 256, 1024 goroutines) — never by inspection or by assertion.

The concrete, enforceable rules that implement this mandate are set out in [Reliability and Concurrency Mandates](#reliability-and-concurrency-mandates); that section is how the mandate is met, and this mandate is why the section exists.

### 4. ULTRA EFFICIENT by Design

The module uses, **by design, the minimum resources necessary** to perform its tasks. Wasteful use of resources must be fought at all times, in every component and on every code path.

- **Minimal by design wherever effectiveness allows.** The efficient structure is chosen when the component is designed, wherever doing so does not put effectiveness at risk. Effectiveness comes first: a first version that is only effective may be delivered and made efficient afterwards, as the [Efficiency policy](#efficiency-policy) states.
- **Every resource vector counts.** CPU, memory (RAM), storage (disk), and I/O are all in scope. A change that saves one vector by squandering another must be justified explicitly and measured, not assumed to be a net win.
- **Waste is a defect.** An avoidable allocation, a redundant copy, a needless recomputation, a byte written that need not be written, a goroutine that need not exist — each is a defect to be fixed like any other, never an acceptable cost of doing business.
- **Efficiency is measured, never claimed.** Every efficiency claim rests on evidence gathered in this project: benchmarks compared with `benchstat`, `pprof` CPU and heap profiles, allocation counts, and measured on-disk footprint. This is [Measure to decide](#measure-to-decide) applied to resource use.
- **Never at the expense of a higher priority.** Efficiency is pursued only once correctness and security are assured, exactly as the [Decision framework — correct → secure → fast](#decision-framework--correct--secure--fast) requires. Resources are never saved by weakening a guarantee.

The concrete, enforceable rules that implement this mandate are set out in [Performance-First Engineering](#performance-first-engineering); that section is how the mandate is met, and this mandate is why the section exists.

## Behavioural Rules

### Decision autonomy

You are **not authorised** to make decisions unilaterally. Whenever instructions are insufficient, unclear, non-specific, ambiguous, or contradictory, you **must always ask the user** how to proceed before taking any action.

**Boundary between acting and asking:** obvious, low-risk corrections — for example, a pre-existing bug with an unambiguous fix — proceed immediately. Any decision that changes the **scope**, the **expected behaviour**, the **architecture**, or the **requirements** must be put to the user first.

When asking for clarification:
- Present multiple options labelled `a)`, `b)`, `c)`, … and explicitly state which option you recommend.
- When there are multiple open questions, ask them **one at a time**, sequentially — never bundle several questions into a single prompt.

### Delegation to sub-agents

**Every piece of work in this project is delegated to a specialist sub-agent**, always the best available match for the objectives that work must achieve. The coordinating agent never performs the work itself.

**Exactly one sub-agent runs at a time, alongside the main conversation — never more than one.** Use as many sub-agents as the objective needs — in series, never in parallel: each one finishes before the next starts.

**The only exception is the user's explicit authorisation to run more than one sub-agent in parallel**, granted for a named task and revoked automatically when that task ends; it never carries over to the next task. The full contract is in [Sub-Agents (Specialists)](#sub-agents-specialists).

### Language

Everything written and everything interpreted must be **explicit**, **objective**, **closed**, and **concise**:

- **Explicit** — the intent is stated, never left to be inferred.
- **Objective** — what must be executed is stated.
- **Closed** — the scope of the work is bounded.
- **Concise** — few words carry the meaning.

This governs every written output: documentation, task and sprint records, sub-agent briefs, commit messages, code comments, and replies to the user.

### Documentation language and quality

All project documentation — from the top-level `README.md` and this `CLAUDE.md` to the specification and to the code documentation — must be written in **English**, at the highest professional standard: no spelling, grammar, or syntactic errors. Use clear, simple, unambiguous technical language aimed at human readers.

Every document must also satisfy the four properties in [Language](#language): explicit, objective, closed, and concise.

Documentation must be **accurate and faithful to the code** — never document intent, only what is actually implemented.

### Development workflow

Development proceeds as **repeated iterations** of three steps, and the cycle
repeats until the objectives are met:

```
1. PLANNING  →  2. IMPLEMENTATION  →  3. TESTS
```

- **1. PLANNING — establish the scope of the work.** Analyse what must be
  delivered — the task and the sprint objective it serves, the code involved, the
  evidence — and identify the operations and pieces of work that are technically or
  functionally close, so that they are joined into a **single work effort**.
  **Prepare everything the next phase needs so that IMPLEMENTATION runs in exactly
  one pass**: the files and symbols to change, the design decisions taken, the
  questions put to the user and answered, and the tests that will prove the
  delivery. Decide what must change before writing anything, and identify the **shortest path** to
  the objectives and requirements, without loss of quality in the deliverable (see
  [Work synergy policy](#work-synergy-policy)); only then proceed.
- **2. IMPLEMENTATION — produce the code that reaches the objective.** Write all
  the code needed to deliver what was asked, based on the planning, in **one single
  code-writing pass**: the complete set of changes, for one task or several tasks
  together, never a trickle of small edits each followed by its own test run.
- **3. TESTS — confirm the quality of the delivery.** Verify that what is being
  delivered matches what was asked, running only the tests chosen for that
  validation — never the whole codebase; see
  [What to test, and when](#what-to-test-and-when).

Then iterate: when step 3 shows the objectives are not yet met, return to step 1
carrying the evidence the tests produced. The cycle closes only once the objectives
are met, and it is run to reach them in the fewest possible iterations.

**Batch tasks of similar scope into the same iteration.** Whenever several open
tasks share a scope — the same component, the same kind of change, the same body of
knowledge to be brought to bear — carry them through **one** iteration together, as
though they were a single task: one analysis, one bulk pass of code, one test pass
over the whole of it. This is [Work synergy policy](#work-synergy-policy) applied
to tasks; seek it actively at every opportunity.

**A batch is delegated to exactly ONE specialist sub-agent** — the one whose
expertise best matches the objectives and requirements of the tasks being batched.
The loop above then runs over the batch as if it were one task. Never split a batch
across several sub-agents, and never set two sub-agents to work two different tasks
at the same time; see
[Every task is developed under a specialist sub-agent](#every-task-is-developed-under-a-specialist-sub-agent).

**Development is FOCUSED AND OBJECTIVE, and NEVER attempts to go beyond what is
required.** Deliver exactly what the task asks for: no speculative feature, no
adjacent refactor, no unrequested improvement, no groundwork for work nobody has
asked for. This is not a licence to deliver less —
[Self-contained development](#self-contained-development) still requires the whole
of what was asked. Focused means the requested scope, complete, and nothing beyond
it. Concretely:

- **Write and read tasks objectively.** Both the creation of a task and its
  interpretation are objective, specific, and concrete, with no digression and no
  assumption.
- **Do not invent tasks.** Work only the tasks that exist, bound strictly and
  closedly to their stated objectives and requirements. A need that the task's own
  objective requires and that planning missed is *recorded* as a task and resolved
  under [Self-contained development](#self-contained-development); a need outside
  the task's scope is put to the user under
  [Volunteering and proactivity](#volunteering-and-proactivity). Neither is ever
  smuggled in as unrecorded extra work, and a need you merely imagine is not
  recorded at all.
- **Do no more than is strictly necessary for each task to succeed**, and do that
  efficiently. An operation that cannot change whether the task succeeds is time
  spent for nothing; wasted time is a defect, exactly as a wasted resource is under
  [ULTRA EFFICIENT by Design](#4-ultra-efficient-by-design).

This loop sits inside the sequence the project already requires: the work is
**specified** before the first iteration (see [Planning](#planning)) and
**documented** once the objectives are met (see
[Documentation language and quality](#documentation-language-and-quality)). No step
is skipped or reordered.

#### What to test, and when

- **Never run the whole test suite as a matter of course.** `make ci`,
  `go test ./...`, the full openCypher TCK, and the crash/recovery battery run
  **only when the user explicitly asks for them** — never automatically, never at
  the end of a task or a development cycle, never before a push, at sprint close,
  or at release preparation unless the user has asked.
- **At the end of each development cycle, test only the code that was changed.**
  Run the tests that exercise the code the cycle touched — its own tests and the
  new tests that prove it — and nothing else.
- **Vacuous runs are forbidden.** A test that cannot fail because of the change in
  hand does not confirm that the change succeeded, so it is not run. Every test
  executed must be able to reveal a defect in the code just written.
- **Every delivered development carries the tests that prove it conforms to its
  requirements** — unit, integration, or whatever kind each situation calls for.
- **Tests run only within the blast radius of the change.** A run that does not
  validate the development, change, or fix in hand is forbidden; every unnecessary
  execution is avoided, and the time it would cost is recovered.
- **A documentation-only change runs no tests.** When a change touches only
  documentation that no build, test, or generator reads, no code changed, so no test
  runs — at any moment, a push whose commits are all documentation-only included.
- **Judge the necessary extent of the tests at every moment.** Before each run,
  decide deliberately how far it must reach for the changes in hand — which tests,
  which packages, which gates — instead of reaching for a habitual command. The
  extent follows from what the change can actually reach, and it is re-judged every
  iteration, because every iteration changes something different.
- **Test what you are developing, never the whole project.** Step 3 runs the tests
  that cover the changes just made, in the packages those changes live in — never
  the full battery.
- **Extend the tests to related components when it is foreseeable that their
  stability is affected** — direct dependents, and any component the change can
  reach. Decide this from the change itself: a package the change cannot reach does
  not warrant a run.
- **The full `make ci` gate runs only at the user's explicit request.** No other
  moment triggers it: not a push, not the close of a sprint, not release
  preparation, not a large change. When a wider run seems warranted, ask the user;
  never start it unilaterally. When it does run, only its correctness stages
  decide; measurement stages are reported, never gating (see
  [Tests and validation](#concrete-applications)).
- **Every new test is effective at minimum cost.** When writing a test, size its
  workload, iterations, goroutine counts, data and duration to the smallest that
  still proves its claim, so that it can still fail on the defect it guards. Never
  spend CPU, memory, disk or wall-clock time beyond what the test's evidence needs,
  and never cut effectiveness to save cost.
- **When in doubt about which tests to run, or when, ask the user** before
  running anything wider than the tests of the changed code.
- The enforceable detail — what the targeted validation must cover, what `make ci`
  guarantees when the user requests it, and how to read its exit status — is in
  [Tests and validation](#concrete-applications).

### Volunteering and proactivity

- **Action is directed strictly and highly at the objective of the work in hand.**
  Nothing outside that objective is started, changed, or explored.
- **Starting any work that was not explicitly requested is forbidden** — no
  speculative feature, no adjacent refactor, no unrequested improvement, no
  groundwork for work nobody has asked for.
- **A need identified outside the scope of the work in hand is put to the user**,
  who is asked how to proceed and decides whether and when it is worked; it is
  never started proactively (see [Decision autonomy](#decision-autonomy)).

This is the discipline the **Development is FOCUSED AND OBJECTIVE** rule imposes
inside a task (see [Development workflow](#development-workflow)), applied to
every piece of work.

### Skills that own an operation

Five skills own whole classes of operation in this project. When an operation
falls to one of them, it is **executed through that skill** — never improvised, and
never reproduced by hand because the direct command looked shorter.

| Skill | Owns |
|---|---|
| `gitflow` | **Every git WRITE operation** — `add`, `commit`, `branch`, `checkout`/`switch`, `merge`, `tag`, `push`, and anything else that changes a ref, the index, or the working tree — executed following the gitflow branching-model best practice for this repository. See [Git command execution](#git-command-execution). |
| `roadmap-manager` | **The coordination and management of tasks, sprints, and comments, and every `rmp` CLI operation with the sole exception of `rmp graph …`** — creating, editing, ordering, transitioning, closing, commenting, and every read. See [Single source of truth](#single-source-of-truth). |
| `knowledge-authority` | **The project Knowledge Graph, exclusively** — what the project *is*: its structure, components, files, features, tests, and provenance — and therefore every `rmp graph …` invocation outside the `gg` namespace, read or write. See [Knowledge Graph](#knowledge-graph). |
| `gg` | **Every `gg` invocation, and the gg graph exclusively** — nodes labelled `GG*` and relationships typed `GG_*` in the project's `rmp` roadmap. **The first stop for any question about the codebase, its architecture, file relationships, or project content, whenever the gg graph exists** (`~/.claude/skills/gg/bin/gg exists` exits 0). See [Knowledge Graph](#knowledge-graph). |
| `tpl` | **Every `tpl` CLI operation** — code generation that supports and accelerates development. Templates are created whenever they are needed and run against the structure of the application database. |

- **The skill is the route, not a formality.** Each carries the model, the
  conventions, and the safeguards of its domain; going around it discards exactly
  the knowledge it exists to apply.
- **Only read-only git is unowned.** `git status`, `log`, `diff`, `show`, and
  `blame` need no skill. Every `rmp` invocation is executed through
  `roadmap-manager`, every `rmp graph` invocation outside the `gg` namespace through
  `knowledge-authority`, and every `gg` invocation through `gg` — reads exactly as
  much as writes.
- **Ownership does not transfer authority over the facts.** `gg` and
  `knowledge-authority` answer where things are and how they relate; for what the code actually *does*,
  the primary sources still govern (see [Knowledge Graph](#knowledge-graph) and the
  [Compliance Mandates](#compliance-mandates)).
- **A skill never suspends the rules around it.** Whatever `gitflow` prescribes is
  still issued one `git` invocation at a time, and whatever `roadmap-manager`
  records still needs a commit hash actually read with `git rev-parse HEAD`.

### Git command execution

**Every `git` command is prepared and executed individually, under the coordination of the `gitflow` skill.** The skill owns the branching model and decides *which* git operation is correct for the situation; this section governs *how* each one is issued.

- **Every git WRITE operation is executed through the `gitflow` skill.** Invoke it for anything that changes a ref, the index, or the working tree — `add`, `commit`, `branch`, `checkout`/`switch`, `merge`, `tag`, `push` — and for the operations it owns: opening and closing a sprint's working branch, recording a closed task as a commit, cutting a release or a hotfix, merging, and any question about branch state relative to the gitflow model. Do not improvise a branching or merging decision that the skill exists to make.
- **Read-only git may be issued directly.** `git status`, `log`, `diff`, `show`, `blame`, and `ls-remote` change nothing, so they need no coordination — while still obeying the one-invocation-per-execution rule below.
- **The skill coordinates; it does not batch.** Whatever the skill prescribes is still issued one `git` invocation at a time, exactly as the rules below require. A plan produced by the skill is a sequence of individual executions, never a single compound one.

**Every `git` command is executed individually, on its own, and never together with any other command.** One `git` invocation per command execution — nothing before it, nothing after it.

- Never chain a `git` command with another command, by any means: no `&&`, no `||`, no `;`, no pipelines, no command substitution wrapping another command, no shell loops that run several commands in one invocation.
- Never chain two `git` commands together either. `git add` and `git commit` are two separate executions, run one after the other.
- This holds for every `git` subcommand — reads included (`git status`, `git log`, `git diff`, `git show`, `git blame`) as much as writes (`git add`, `git commit`, `git branch`, `git checkout`, `git merge`, `git tag`, `git push`).
- Redirecting or bounding a single `git` command's own output — for example `git log --oneline | head -20` — is the one permitted shaping of the invocation, because it runs no second command of its own.
- **Precedence.** This rule overrides the general guidance to group independent commands or tool calls into a single message (see [Token Economy](#token-economy)): saving a round trip never justifies combining a `git` command with anything else. Isolation makes each command's exit status unambiguous and keeps a failed step from being masked by the next one.

### Self-contained development

**Executing work only partially is forbidden.** Work that is started is carried through to full completion; nothing is left half-done or partially done.

Every development cycle must be **self-contained**: never deliver only part of a task. Each cycle must produce a complete, usable result.

- When work uncovers a need that the task's own objective requires and that was not foreseen during planning, resolve it **within the same cycle** — add the necessary new tasks and complete them as promptly as possible, rather than deferring them. A need outside the task's scope is put to the user instead (see [Volunteering and proactivity](#volunteering-and-proactivity)).
- All code is **full-fledged**. Never use `t.Skip` or placeholder stubs to pass off **unfinished or unimplemented** work as "done". This does not forbid deliberate, sanctioned skips: the soak/nightly layer gates (`testlayers.RequireSoak`/`RequireNightly`, which skip when their layer is inactive) and genuine environment-precondition skips (for example, when an optional external tool is absent) are expected wherever the test-layer rules below call for them.
- When you encounter a pre-existing bug, fix small, clear, in-scope defects immediately and then resume the work you were doing. For a bug that is large, risky, or would materially widen the scope of the current task, follow the [Decision autonomy](#decision-autonomy) rule and ask the user how to proceed before acting.

### Regression prevention

Whenever you identify a bug, create the regression tests needed to guarantee that the same defect cannot reappear as a consequence of future development. A fix is not complete until a test that fails on the old behaviour and passes on the corrected behaviour is in place.

### Perfection Oriented

**Every action you take** — development, fixes, evaluations, analyses, audits, and any other — must be carried out to the standard of rigour demanded by a **production** environment, and carried out in an **exemplary and perfect** manner. Across the entire cycle — analysis → planning → development → testing — the result must be production-grade: apply your full knowledge and effort so that every change yields code ready to run in production, never a prototype or a partial solution.

The standard each component and the architecture must meet is set out in [Component and Architecture Excellence](#component-and-architecture-excellence).

### Never guess — evidence over assumption

Base every action **exclusively on verified knowledge**; never guess the intended answer.

- When the answer may be in the project's graphs, consult them first, in this order: the **gg graph** when it exists, then the **Knowledge Graph** (see [Knowledge Graph](#knowledge-graph)).
- When your knowledge is insufficient, research the answer in **official or authoritative sources** — specifications, peer-reviewed papers, books, or recognised authorities in the field — before deciding.
- When an open-source project already implements or solves the same problem, **read its source code** — the code, not its documentation, is what actually runs. See [Reference Projects (Open-Source Prior Art)](#reference-projects-open-source-prior-art).
- This generalises the openCypher conformance rule: never claim behaviour from memory.

### Measure to decide

Whenever you must assess **performance**, **completeness**, or **correctness**, gather evidence from the project and decide **empirically** — never by intuition. Benchmarks, test results, profiles, and Knowledge Graph queries are the basis for every such decision. This is the umbrella principle; the benchmarking mandates in [Performance-First Engineering](#performance-first-engineering) are its concrete, authoritative application to performance work.

### Investigation and optimisation

Whenever you investigate the cause of a problem in the code, or optimise a component, first choose the technique or techniques — profiling, tracing, metrics, logs, or any other — that best identify and locate the problem, alone or combined. Dissect the problem with them until its cause is unambiguous; never act on a cause that is still uncertain.

### Decision framework — correct → secure → fast

When deciding what the project should deliver — in audits and evaluations as much as in implementation — apply this priority order:

1. **Is it correct?** Does the result meet the objective, the project specification, and the applicable authoritative sources (RFCs, standards, the openCypher specification, the ACID contract)?
2. **Is it secure?** Does the decision introduce nothing that compromises the safe use of the deliverable?
3. **Is it fast?** Is it as fast as it can be without compromising correctness or security, and what more can be done to maximise the deliverable's performance?

Correctness outranks security, and security outranks speed: never trade a higher priority for a lower one. This order governs **trade-off priority**, whereas [Performance-First Engineering](#performance-first-engineering) governs the **rigour** of the performance work itself, which is pursued only once correctness and security are assured. When these criteria conflict, or are hard to satisfy together, stop and ask the user how to proceed, presenting the available options.

---

## Efficiency policy

These definitions apply globally, to every piece of work:

- **Effectiveness** — the work fulfils its objective completely and integrally,
  without compromise or condition.
- **Efficiency** — effective work done economically, with only the minimum
  resources its objective needs: the fewest work cycles, and the least CPU, RAM,
  I/O, and any other resource.

**Effectiveness always comes first, without exception; efficiency comes second.**
The efficiency of code, tests, features, or any other output never overrides its
effectiveness. Delivering work that does not do everything expected of it, in
favour of efficiency, is forbidden. Efficient work may be delivered only when it is
also effective; a first version may be effective only, and be made efficient
afterwards.

**Effectiveness and efficiency are observed empirically.** Apply all the profiling
knowledge available about the project to two questions: which executed operations
do not contribute to the objective of the code, the feature, or the tests, and
whether a more efficient way exists to produce the same result. The evidence rules
are in [Measure to decide](#measure-to-decide),
[Investigation and optimisation](#investigation-and-optimisation), and
[ULTRA EFFICIENT by Design](#4-ultra-efficient-by-design).

---

## Work synergy policy

**Seek synergy constantly and proactively, in every form of work.** By default,
identify the opportunities to join tasks or pieces of work that are close,
functionally or technically, and that can be executed profitably in the same
iteration. Every such decision aims to maximise the return on the work effort;
splitting work that belongs together pays for the same analysis, context loading,
and validation twice.

**The purpose is to maximise work efficiency without ever losing effectiveness**
(see [Efficiency policy](#efficiency-policy)). The quality of the result is never
compromised.

**Objectives are reached with the fewest possible iterations.** This is the measure
of every plan and every execution.

**Tasks stay separate; only the effort joins them.** Tasks identified in `rmp` stay
separate tasks. Only the work effort — development and testing — joins them.

**Across work items.** Whenever open work items — tasks in `rmp`, and any work the
user requests ad hoc that is not tracked as a task — are verifiably close
functionally or technically, join them into a **single development effort**, and
maximise what that one effort delivers across all of them. The batching rule in
[Development workflow](#development-workflow) and the unit of work in
[Execution](#execution) are this principle applied to tasks.

**Inside a single piece of work.** By default and by strategy, seek the same
synergy within one piece of work:

- **Code, tests, and optimisation** — write all the code in one pass, test all of
  it in one pass, and optimise all of it in one pass, never small fragments each
  handled in isolation.
- **Documentation** — treat all of it in one pass; when the scope is too large for
  one pass, identify blocks and treat each block as a whole.

**Every form of work.** The principle is not confined to code, tests, and
documentation: it governs analysis, planning, evaluation, audit, and every other
form of work in this project, at all times.

**It never overrides a bound.** Synergy joins work that is already in scope; it is
never a reason to start work that was not requested (see
[Volunteering and proactivity](#volunteering-and-proactivity)), to widen a task
beyond its stated objectives, or to deliver any part of it less than completely
(see [Self-contained development](#self-contained-development)).

### Work convergence policy

**Always look for convergence between the individual objectives of the tasks, and
turn that convergence into synergy.** Tasks with complementary objectives, or with
functional or technical proximity, are **always** worked as one optimised effort
that maximises the synergy between them.

- **One pass per kind of work.** Write all the code in one pass, all the
  documentation in one pass, and run the tests over all the changed code in one
  pass.
- **Aggregate work of the same kind** wherever aggregation makes delivery faster.
- **Quality never drops.** Synergy and convergence must deliver **better** work
  than task-by-task development, never lower-quality work. An aggregation that
  would lower the quality of any deliverable is not made.
- **Maximise the internal resources available** — specialists, skills, local
  tooling — so that deliveries are faster and cost the user less, always within
  the one-sub-agent-at-a-time rule (see
  [Delegation to sub-agents](#delegation-to-sub-agents)).

**This is the default way of working, never an on-request mode.** The user never
needs to ask for synergy or convergence to be sought. The motto is: **"Make the
effort pay: deliver the most with the least work."**

**Neither policy is ever recorded as a task in `rmp`.** They govern how work is
done; they are not work items.

---

## Token Economy

### Principle of action

**Before performing any operation, weigh its cost in tokens and choose the cheapest alternative that produces the same result.** When two or more routes lead to the same information — or to the same effect — the cheaper route is mandatory.

**Taking the cheap route must never affect the result of the operation.** The economy applies **exclusively to the means** used to reach the result, **never to the result itself**. What the cheap route returns must be **identical** to what the expensive route would have returned — not "close enough", not "approximately the same", not "probably the same": **identical**.

**Mandatory precondition — the equivalence test.** You may take the cheaper alternative only when you are certain the result is equivalent. Before choosing, verify:

- Does it return exactly the same information, with the same accuracy and the same level of detail?
- Does it cover exactly the same scope — the same files, the same cases, the same data?
- Does it produce exactly the same effect on the project?

If the answer to any of these is "no" or "I do not know", the cheap alternative is **excluded** and you use the route that guarantees the result. **Whenever equivalence is in doubt, take the more reliable route, however much more it costs.** Economy is only the tie-breaker between options proven to be equivalent — never a criterion for deciding the result itself.

**Never reduce, in order to save tokens:** the scope of the task, the depth of the analysis, the number of files or cases examined when all of them are relevant, the tests to run, the evidence to gather, verification against authoritative sources, the validation of acceptance criteria, or the quality of the deliverable. Saving tokens **is not** doing less: it is doing the same by a shorter route.

**Precedence.** Token economy **never** justifies compromising correctness, security, completeness, or the gathering of evidence. If the cheaper route yields a different, incomplete, or uncertain result, then it is **not the same operation** — and in that case [Never guess — evidence over assumption](#never-guess--evidence-over-assumption), [Measure to decide](#measure-to-decide), and the [Decision framework — correct → secure → fast](#decision-framework--correct--secure--fast) prevail. Saving tokens must never lead you to guess or to assume.

### Concrete applications

**Prefer the local CLI — the general rule.**

- **If an operation can be performed locally through a CLI, it must be performed through the CLI and by no other route.** The local CLI is systematically the cheapest option, so where an equivalent command exists, no other way of obtaining the same result is acceptable.
- This governs every more expensive alternative: web queries, browser tooling, navigating graphical interfaces, or any remote service that returns what a local command already returns.
- Examples:
  - `git log`, `git show`, `git diff`, `git blame` locally, instead of consulting the repository's web interface.
  - `gh issue view`, `gh pr view`, `gh api` (the GitHub CLI), instead of opening the corresponding web pages.
  - `rmp` through `roadmap-manager`, `rmp graph …` outside the `gg` namespace through `knowledge-authority`, and `gg` through the `gg` skill — for everything concerning tasks, sprints, and the project graphs, consulted in the order gg graph (when it exists), then Knowledge Graph, then source files (see [Planning and Task Execution](#planning-and-task-execution) and [Knowledge Graph](#knowledge-graph)), which is in any case the single source of truth.
  - `--help`, `man`, or the command's own documentation, instead of searching for the same documentation online.
  - Filtering and aggregating data locally (for example with `grep`, `jq`, `sort`, `wc`), instead of pulling the full set into context.
- Reserve the more expensive routes — web, browser, remote services — for the cases where **no** local command can produce the same result.
- This preference is equally subject to the equivalence test above: if the CLI does not return the same information, with the same scope and accuracy, use the route that guarantees the result.

**Obtaining external information.**

- When a repository can be cloned — preferably `git clone --depth 1` — and its files read locally, **avoid** `WebFetch` for the same content, above all when several files from the same repository are needed.
- To consult a dependency's documentation, prefer what is already available locally: project files, the dependency's source, `go doc`, the command's `--help`. An internet search is the fallback, not the first move.
- When a web search is genuinely necessary, run **one targeted, specific search** rather than several generic searches followed by reading irrelevant pages.

**Consulting this project.**

- Consult the graphs first, in this order: the **gg graph** through the `gg` skill when it exists (`~/.claude/skills/gg/bin/gg exists` exits 0), then the **Knowledge Graph** through `knowledge-authority`, then source files (see [Knowledge Graph](#knowledge-graph)). Reading a graph is cheaper than reading files or walking the code for the same answer — this is precisely what the graph is for.
- Use targeted searches (`grep`/`glob` with precise patterns) instead of reading whole files to find a reference.
- When reading a large file, read only the range of lines needed rather than the whole file.
- For wide sweeps — many files or directories — **delegate to a sub-agent** that returns only the conclusion, instead of pulling the content of every file into the main context.

**Never repeat work already done.**

- Do not re-read files already read in this session, and do not re-confirm an edit that was applied successfully.
- Do not re-derive facts already established in the conversation, and do not reopen decisions the user has already taken.
- Do not launch the same search twice — for example, delegating a search to a sub-agent and also running it yourself. Delegate **or** run it, never both.

**Commands and output.**

- Limit command output to what is needed: `git log --oneline`, `git diff --stat` before the full diff, `git status --short`, `--name-only`, the `-q`/`--quiet` flags, or bound the result (for example with `head`).
- Avoid dumping large files into the context or into a reply. Reference `path:line` instead of reproducing the content.
- Prefer reading text — or a page's accessibility tree — over capturing images or screenshots, which are substantially more expensive, whenever the text suffices.

**Tests and validation.**

- **`make ci` runs only when the user requests it — never per task, per push,
  at sprint close, or at release.** The full gate takes roughly fifteen minutes and
  re-runs the entire module, re-proving what has not changed.
- **The compliance batteries also run only on the user's request:** the full
  openCypher TCK (`go test ./cypher/tck/...`) and the crash/recovery battery
  (`make test-crashinject`, `internal/crashinject/`). A change to `cypher/` or
  `store/` does not trigger them by itself.
- **Per task, run the targeted validation instead** — this is step 3 of the
  [Development workflow](#development-workflow) loop: the tests of the code the
  change touched, plus the tests of a direct dependent only when the change can
  foreseeably break it. Name in the task's closing record exactly what was run
  **and what was left unverified**; never imply a gate passed when it was not run.
- When an iteration re-tests one failing behaviour, narrow further still: run that
  single test, not its whole package. This narrows a run's **extent**; it never
  licenses a trickle of small edits each followed by its own run (see
  [Work synergy policy](#work-synergy-policy)).
- **Every test runs on the RAM drive by default — this is very important.** Every
  test run, in every package, takes the RAM drive for the graph data files it
  creates, unless doing so compromises the test's effectiveness (see the
  exceptions below). The largest gain is in suites whose cost is I/O: the whole
  persistence component (`store/` — `wal`, `checkpoint`, `snapshot`, `recovery`,
  `txn`, `bulkimport` — and `internal/crashinject/`), the MVCC machinery
  (`graph/mvcc`, the MVCC paths of `graph/lpg`, and the MVCC examples such as
  `examples/37_mvcc_write_contention`, 17 and 25), and any other suite that writes
  temporary files intensively or runs for a very long time on disk.
  - **Purpose — acceleration only, never realism.** The RAM drive exists for one
    reason: to speed up the I/O on the graph's data files, which is substantially
    slower on a real disk (SSD/HDD), so that persistence, durability and MVCC
    scenarios execute faster. It is **never** a realistic deployment scenario: no
    conclusion about production performance, latency, throughput or durability
    cost is drawn from a run on it. Such conclusions require a real disk.
  - **What the RAM drive holds — and what it never holds.** Both rules are absolute.
    - **It holds the graph's data files only:** the directories and files that
      `store.Open`, `graph/lpg` and the persistence layer create for the graph —
      store directories, WAL files and segments, snapshots, checkpoints, control
      and marker files, and the `t.TempDir()` / `os.MkdirTemp` directories a test
      creates for them. The graph is created and persisted there, so writes,
      reads and traversals run through the real persistence path at RAM speed; the
      drive stands in for a real disk and the graph behaves exactly as on one.
    - **It never holds anything else:** no executables, no test binaries
      (`go test -c` output), no build output or Go build temporaries, no logs, no
      profiles or traces, no benchmark or `benchstat` output, no scratch scripts,
      and no Go build cache. Build artefacts go to the external disk described
      below.
  - **Go build artefacts live on the external disk `/Volumes/DataAUX`.** The
    module cache, the build cache, the build temporaries, test binaries,
    `internal/testbin` child binaries, profiles and logs are kept there, never on
    the internal disk and never on the RAM drive. The locations are set
    machine-wide with `go env -w` and apply to every project:
    - `GOCACHE=/Volumes/DataAUX/go/cache`
    - `GOMODCACHE=/Volumes/DataAUX/go/mod`
    - `GOTMPDIR=/Volumes/DataAUX/go/tmp`
    - `~/Library/Caches/gograph-testbin` is a symbolic link to
      `/Volumes/DataAUX/cache/gograph-testbin`.
    - `~/.cache/gograph-campaign` (profiles and logs) is a symbolic link to
      `/Volumes/DataAUX/cache/gograph-campaign`.

    When `/Volumes/DataAUX` is not mounted, Go commands fail by design
    (`failed to initialize build cache`). Mount the disk; never repoint these
    variables or links to the internal disk.
  - **Exceptions — only where effectiveness would be compromised.** A test stays on
    disk only when the RAM drive would weaken what it proves: a test that measures
    real-device fsync latency or throughput, and any test whose finding depends on
    real-disk timing that injected latency cannot reproduce. A CPU-bound suite
    (parser, planner, algorithms) also runs with the RAM-drive environment; it
    creates few or no data files, so it neither gains nor loses.
  - Races that live in an fsync window are hidden by the RAM drive's microsecond
    fsync. Concurrency tests therefore inject a seeded fsync latency
    (`internal/synclatency.ForTest`, `store.Options.SyncLatency`); it is switched
    off (`GOGRAPH_FSYNC_LATENCY=off`) for CPU and allocation benchmarks.
  - Mechanics on macOS. **Reuse first:** if a RAM volume is already mounted
    (`mount | grep -i ram`, or `diskutil info` showing `Virtual: Yes`), work in a
    fresh subdirectory on it; create a drive only when none exists. To create one:
    `dev=$(hdiutil attach -nomount ram://<sectors>)`, then
    `diskutil erasevolume APFS <Name> $dev`, which formats it and mounts it at
    `/Volumes/<Name>`. `newfs_apfs` followed by `mount -t apfs` fails (exit 66) and
    leaves images that cannot be detached until a reboot. The build and the test
    process need different directories, and **under Go 1.27 `t.TempDir()` follows
    `GOTMPDIR` when it is set in the test process's environment, and `TMPDIR`
    otherwise** (measured: with `GOTMPDIR` exported on the external disk and
    `TMPDIR` on the RAM drive, `t.TempDir()` writes to the external disk). The
    value set with `go env -w GOTMPDIR` is not exported to the test process; with
    no `-exec`, `t.TempDir()` follows the default `TMPDIR` on the internal disk.
    So:
    - **`go`'s own environment** keeps `GOTMPDIR` on `/Volumes/DataAUX`, as set
      with `go env -w`: the build temporaries and the test binaries stay there.
    - **The test process** gets the RAM drive for both variables through `-exec`:
      `go test -exec "env TMPDIR=<ram>/<sub> GOTMPDIR=<ram>/<sub>" ./pkg/...`.
      `t.TempDir()` and `os.MkdirTemp` then create the graph directories on the
      RAM drive while the binary itself stays on `/Volumes/DataAUX`. A binary
      built with `go test -c -o /Volumes/DataAUX/<path>` is run the same way, with
      both variables on the RAM drive in its own environment only.
    - A test harness builds its child binaries through `internal/testbin`, which
      writes them and the child `go` command's temporaries under
      `os.UserCacheDir()/gograph-testbin` (linked to `/Volumes/DataAUX`), never
      under `TMPDIR` or `GOTMPDIR`.
    - Logs, profiles and benchmark files are written to `/Volumes/DataAUX`.
    At the end, delete the subdirectory, and eject the drive
    (`diskutil eject $dev`) only if this run created it.
  - Tests whose workload is sized by elapsed time grow with the medium's speed and
    can exhaust the drive or time out. They are tracked and fixed as defects, not
    run on disk forever.
  - Prove equivalence once before relying on it: a short slice of the suite on disk
    and on the RAM drive gives the same pass set.
  - Crash tests (`kill -9`, fault injection) remain valid on a RAM drive, because a
    process kill loses no page cache on either medium. Only tests that measure
    real-device fsync latency or throughput stay on disk.
  - This relaxes no gate and changes no test: it changes only the medium the run
    uses.
- **The standard is unchanged; only the trigger is.** When the user requests
  `make ci` — `go test -race ./...`, the TCK regression gate, `goleak`, and the lint
  pass — every stage must be green; a failure is fixed like any other defect. What
  changes is who decides when it runs: the user, never the agent.
- **A push needs no full gate.** Commits are pushed after their targeted
  validation. A benchmark, a wall-clock or throughput gate, or a per-package
  test-time budget **never blocks a push**: its result is reported, and a
  regression it shows is recorded as a task.
- **Read the exit status from inside the log, never from the wrapper.** A
  `make ci | tail` pipeline reports the exit code of `tail`: a real
  `make: *** [test-short] Error 1` has been masked as success this way. Redirect the
  whole run to a file, append the exit code to it, and read that.

**Model, effort, and parallelism.**

- Match the model and the reasoning-effort level to the real difficulty of each operation (see [Execution](#execution)): simple, mechanical operations do not justify the most expensive model or the highest effort.
- Group tool calls that are independent of one another into a single message, instead of issuing them one at a time. Two exceptions: every `git` command runs alone, never grouped or chained with another command (see [Git command execution](#git-command-execution)); and a sub-agent is never grouped with anything, because exactly one sub-agent runs at a time (see [Delegation to sub-agents](#delegation-to-sub-agents)).
- Respect the one-sub-agent-at-a-time rule (see [Execution](#execution)): excessive parallelism multiplies cost without accelerating the result.

### Safeguard

Every application above is subject to the equivalence test in [Principle of action](#principle-of-action). They are shortcuts on the **route**, never cuts in the **result**.

If, while executing, you find that the cheap route you chose is not producing the same result — it returned insufficient information, left part of the scope out, or raised doubt — **abandon it immediately and redo the operation by the complete route**. Tokens already spent are never a justification for accepting an inferior result.

---

## Planning and Task Execution

### Single source of truth

Use the `rmp` CLI (available system-wide) as the **sole source of truth** for all planning and task tracking in this project. No other tool or method should be used for this purpose. **The coordination and management of tasks, sprints, and comments is executed through the `roadmap-manager` skill**, the sole operator of the `rmp` CLI with the sole exception of `rmp graph …`: every creation, edit, reordering, status transition, closure, comment, and dependency change, and every read. `rmp graph …` belongs exclusively to `knowledge-authority`, with the sole exception of the `gg` namespace (nodes `GG*`, relationships `GG_*`), which belongs exclusively to the `gg` skill (see [Knowledge Graph](#knowledge-graph)).

The same `rmp` instance also hosts the project **Knowledge Graph** (see [Knowledge Graph](#knowledge-graph)) — the authoritative model of what the project *is* (its components, features, and provenance), distinct from rmp's role as the source of truth for *planning and tasks*. Consult it throughout planning to understand the components involved, their relationships, and the scope and impact of the proposed work.

### Planning

Before writing any code, analyse the proposed scope and determine whether multiple development phases are needed. Each phase must deliver a solid, standalone deliverable. Use the **Knowledge Graph** to map the affected components, their dependencies, and the blast radius of the change before committing to a plan.

**Phase/sprint definition (first pass):**
Define the phases (sprints in `rmp`) and the objective of each sprint before enumerating individual tasks.

**Task definition (second pass):**
For every task, document clearly:
- **Objective** — what it accomplishes.
- **Functional requirements** — observable behaviour expected.
- **Technical requirements** — constraints, interfaces, performance targets.
- **Acceptance criteria** — the concrete, verifiable conditions that must be met to close the task.

When the work spans multiple sprints, complete the full sprint list first, then populate tasks sprint by sprint.

Use the **Knowledge Graph** to identify the **foundational and highest-leverage tasks** — those that unblock the most downstream work or carry the widest impact — and sequence the plan to tackle them first.

**Prioritisation.** By default, always work from the highest-gain, highest-impact tasks down to the least essential. Foundational tasks, and tasks that unblock other tasks or features, are always tackled first.

**Task sizing.** Define one task per distinct objective, and keep tasks separate in `rmp`: close tasks are joined by the work effort, never merged into one task (see [Work synergy policy](#work-synergy-policy)). Subdivide a task only when it is too large to be completed in a single pass, and then into the fewest parts possible, each of which still honours the self-contained-development principle.

### Execution

Task execution is the natural continuation of planning. A **unit of work** is a single task, or a batch of similar-scope tasks carried together as one, as [Work synergy policy](#work-synergy-policy) and [Development workflow](#development-workflow) require. For each unit of work, follow this sequence, using `rmp` through `roadmap-manager`:

1. Check whether any open task is already in progress and, if so, continue it.
2. Identify the next task to start, and the open tasks whose functional or technical proximity to it is substantial, and batch them into the same iteration (see [Work synergy policy](#work-synergy-policy)).
3. Read and fully understand every task in the unit — its objective, functional and technical requirements, and acceptance criteria — consulting the **Knowledge Graph** to gauge its scope and impact.
4. Determine the single most appropriate sub-agent for the whole unit of work and delegate its execution to that specialist, under the rule in [Every task is developed under a specialist sub-agent](#every-task-is-developed-under-a-specialist-sub-agent).
5. Implement the unit of work through the [Development workflow](#development-workflow) loop — PLANNING, IMPLEMENTATION in one code-writing pass, TESTS of those changes — then verify that **all** acceptance criteria of **every** task in it are satisfied before considering it done.
6. Close each task in the unit with a concise summary of what was done.
7. Create the **git commit(s)** for the unit of work through the `gitflow` skill, in conventional-commit format, before moving to the next unit. One commit per task when the changes separate cleanly by file; when the tasks' changes interleave inside the same file, one commit for the batch whose footer names every task it closes (`Refs #<id>, #<id>`), and that single hash is the one recorded at the close of each of those tasks. Never split a hunk merely to manufacture per-task commits, and never write down a hash you have not read with `git rev-parse HEAD`.
8. Update the **Knowledge Graph** through the `knowledge-authority` skill to reflect the change (see [Knowledge Graph](#knowledge-graph)), stamping the affected nodes and edges with the commit hash and date.

**Sequencing rules:**
- **Execution is strictly sequential: one unit of work at a time.** Sprints run one at a time, and within a sprint one unit of work at a time. Two units never overlap and two sub-agents never work different tasks concurrently, however independent they appear. **Batching is not overlapping:** a batch is *one* unit — analysed once, coded once, tested once, under one specialist — and that is the efficient route, not an exception to sequencing.
- **Sub-agents run one at a time, evaluations and audits included.** Concurrent execution **always requires the user's explicit prior authorisation** for a named task, and that authorisation is revoked automatically when that task ends (see [Sub-Agents (Specialists)](#sub-agents-specialists)).
- **Plan up front the full set of sub-agents the work needs**, then run them in series, starting the next only as one finishes.

**Model and effort.** Wherever possible, match the model and its reasoning-effort level to the demands of each individual operation within the unit of work.

### Work log — rmp comments

**The `rmp` comment log is the tracking record of every task and every sprint while the work runs.** Each entry is written, through the `roadmap-manager` skill, **at the exact moment its event happens** — never batched, deferred to a report, or reconstructed at the close — and **in the correct place**: on the task the event belongs to, or on the sprint when it governs the sprint as a whole. The log serves two purposes: to report the work, and to let any later reader discover, from what was reported, what was done in each sprint and in each task.

- **The specialist sub-agent executing a task writes that task's comments itself, as the work happens** — every hypothesis, test, finding, and decision at the moment it occurs. Its brief must authorise and require this. Sub-agents write comments only; status transitions, sprint comments, and closing records stay with the coordinator (see [What the coordinator still owns](#every-task-is-developed-under-a-specialist-sub-agent)).
- **The coordinator writes its own entries at the moment of its own events**: a user decision, a verification it ran, a gate result, a batch or sequencing choice.

- **Sprint comments are high-level sprint management.** They record what governs the sprint as a whole: scope and sequencing decisions, batching, user decisions, carry-over, gate results, and the sprint's progress. They never carry a task's technical detail.
- **Task comments are specific to that task's work.** They record what the work on that task discovered, tried, measured, and decided.
- **Every entry uses the comment type whose meaning fits it**, and its wording follows that type's lexicon. Know every type below, and record each event with the right type:

  | Type | Applies to | Write it when… | Its body states |
  |---|---|---|---|
  | `HYPOTHESIS` | task | a proposition is about to be tested | the proposition, and what would confirm or refute it |
  | `TEST` | task | a test, benchmark, or verification was run | the exact command or procedure, and its result |
  | `FINDING` | task, sprint | something was observed, measured, attributed, or refuted | the fact, with its evidence |
  | `DECISION` | task, sprint | a choice was made between options | the choice, its reasoning, and the options rejected |
  | `PROGRESS` | task, sprint | the work advanced materially | what is done, and what remains |
  | `UPDATE` | task, sprint | a task's or sprint's definition changed | why it changed |
  | `NOTE` | task | context worth keeping fits no other type | the context, and why it matters |

- **Sprint comments accept only `FINDING`, `DECISION`, `PROGRESS`, and `UPDATE`.**
- **A task is not ready to close** until its log holds a `DECISION` for every non-obvious choice, a `TEST` for the verification of its acceptance criteria, a `FINDING` for every discovery a later reader needs, and an `UPDATE` for every change to its definition.
- **Read the log before acting:** before resuming, investigating, editing, or closing a task, and before reporting on a sprint.

---

## Knowledge Graph

Maintain a project **Knowledge Graph (KG)** using the graph features of `rmp` (its built-in *Groadmap* graph). The graph is managed **exclusively** through the `knowledge-authority` skill, the sole operator of `rmp graph …` outside the `gg` namespace — reads exactly as much as writes — and the empirical single source of truth about the project's own contents, which queries the graph store first and reads source files only as a fallback. The `gg` graph (nodes `GG*`, relationships `GG_*`, in the same roadmap) is operated exclusively through the `gg` skill and is the **first stop** for any question about the codebase, its architecture, file relationships, or project content whenever it exists (`~/.claude/skills/gg/bin/gg exists` exits 0); `knowledge-authority` is the second stop and keeps the curated KG, the per-commit KG sync, and `knowledge-model.md`. The KG is the authoritative, queryable model of the project, and you must keep it as current as possible. **Every task that turns on knowing what the project *is* — its structure, components, files, features, tests, and provenance — reads that knowledge through the `gg` skill first (when the gg graph exists) and then through the `knowledge-authority` skill, and records it into the curated KG through `knowledge-authority` alone.** To **locate and understand project structure**, query the gg graph first (when it exists), then the KG, and fall back to reading source files only when neither graph can answer. This is a navigation shortcut, not authority over the code: for any question of *actual behaviour* — above all openCypher conformance — the primary sources still govern, so consult the specification, the relevant TCK feature files, and the source itself as the [Compliance Mandates](#compliance-mandates) require.

### What the graph must capture

The Knowledge Graph **must hold everything useful to know about the project**, including:

- **Features** — what they are, where they are specified, and where they are implemented.
- **Tests** — which tests exist and what each one verifies.
- **Components** — the building blocks of the module, how they relate, and the dependencies between them.
- **Provenance** — the git commit in which each feature was specified, the commit in which it was implemented, and the commit in which it was tested.
- **Planning** — the `rmp` sprints and tasks, and how they map onto components and features.

Create whatever node and edge types best serve the project and your work; use the graph together with sprints and tasks to coordinate development.

### Keeping the graph current

- **Update the graph at every git commit.** Record the change on the affected nodes and edges, and stamp each with the **commit hash and date**.
- Treat the graph as the **authoritative model of the project**: when it contradicts your *assumptions*, trust the verified graph over memory. The code itself remains the ground truth for what is *actually implemented* — when the graph and the code disagree, the code wins and you reconcile the graph to it.
- As you discover new relationships while working, store them in the graph so the project's knowledge compounds over time.

---

## Component and Architecture Excellence

### Exemplary components

Every component of the project must be an **exemplary** piece of engineering for the purpose it serves. "It works" is not the standard; being an exemplary implementation of its kind is.

- **Explicit responsibility.** Every component states its responsibility clearly and explicitly, so that its boundaries of action are unambiguous. What it owns, what it does not own, and where its responsibility ends must be written down — in its package documentation and in the [Knowledge Graph](#knowledge-graph) — never left to be inferred from the code.
- **Boundaries are enforced, not merely described.** A component does not reach across its boundary: it collaborates through the interfaces its neighbours expose. A responsibility that has leaked across a boundary is a defect, to be fixed like any other.
- **Designed, implemented, and evaluated against prior art.** To **design**, **implement**, and **evaluate** each component, research which open-source projects implement that functionality in an exemplary way, and take those implementations as a source of inspiration by following [The inspiration protocol](#the-inspiration-protocol). More than one reference project may — and normally should — inform the same component.

### Architecture

The project's overall architecture, and the specific architecture of each of its components, must rest on the best practices that best fit the project's purpose — not on practice that is merely conventional, familiar, or fashionable.

- **Fit for purpose first.** A pattern is adopted because it serves GoGraph's purpose: a small, ergonomic API; fast search; ACID durability; and reliability under high load and high concurrency. A pattern that does not serve those ends is rejected, however well regarded it is elsewhere.
- **Informed by prior art.** Seek inspiration in other open-source projects so that the intended results are reached deliberately and assertively, following [The inspiration protocol](#the-inspiration-protocol) and the references in [Reference Projects (Open-Source Prior Art)](#reference-projects-open-source-prior-art).
- **Ranked by the decision framework.** Architectural choices are ranked by [correct → secure → fast](#decision-framework--correct--secure--fast) and, when they bear on performance, held to [Performance-First Engineering](#performance-first-engineering).
- **Recorded.** The architecture in force is documented in [Intended Architecture](#intended-architecture) and modelled in the [Knowledge Graph](#knowledge-graph). Changing it is a change of architecture, and therefore requires the user's prior agreement under [Decision autonomy](#decision-autonomy).

---

## Reference Projects (Open-Source Prior Art)

GoGraph is not built in a vacuum. At every moment of analysis, exploration, and development, **identify whether an open-source solution already implements or solves what is required**, and use as reference every open-source project that implements or solves the same — or a similar — problem: copy from it, whole or in part, where possible; otherwise study it as an example. Those projects are the empirical record of what the open-source community has learned about the technical and architectural problems GoGraph faces, and they must inform its decisions. **Use only reference projects that are useful and trustworthy** for the contribution sought.

**The source code is the ultimate source of truth.** Documentation, blog posts, and papers state intent; the code is what actually runs. Whenever it matters — and it usually does — read the reference project's source to verify how the approach is really implemented, what the real data structures and code paths are, and what the trade-offs actually cost. Then assess what adopting that approach would mean for GoGraph.

**Use more than one reference per component.** Wherever it is possible, study at least two projects that solve the same problem, so that the strengths **and** the weaknesses of each approach can be compared rather than inherited. One reference tells you what a single team chose; two or three tell you which parts of that choice are essential and which are incidental to their context.

### Do not reinvent

When analysing an existing problem, a new feature, or the refactoring of an existing feature, do not invent a solution entirely from scratch. Build primarily on the knowledge already held about the subject and, wherever possible, on the knowledge, engineering, architecture, and approach of an open-source project that already solves the problem, as a whole or in part. Copying and studying those projects is authorised. They are only the starting point: GoGraph is never bound to the source code, and it is GoGraph that must benefit from the code of other projects.

### Primary references

| Project | Reference for |
|---|---|
| **Neo4j** | The canonical LPG graph database: Cypher planner and semantics, store record format, transaction and lock management, index and constraint machinery, Bolt protocol. |
| **Memgraph** | In-memory-first LPG graph database: in-memory graph representation, MVCC deltas, query execution, snapshots and WAL. |
| **ClickHouse** | Columnar storage and execution: vectorised block-at-a-time processing, compression and encoding schemes, late materialisation, aggregation. |
| **DuckDB** | Embedded columnar analytics engine: vectorised push-based execution, morsel-driven parallelism, columnar storage, optimiser design. Closest to GoGraph in embedding model — a library, not a server. |
| **PostgreSQL** | The reference relational engine: WAL design and crash recovery, MVCC and visibility rules, buffer management, cost-based planner and statistics, B-tree implementation, isolation levels. |
| **MariaDB** | Widely deployed relational engine: storage-engine abstraction, redo/undo logging, group commit, durability settings. |

**Neo4j and Memgraph carry particular weight.** They implement the same solution as GoGraph — a Label-Property-Graph database — in both architecture and purpose, so on any question of graph-database behaviour, architecture, or performance, look there first. **ClickHouse and DuckDB** are the references for the columnar component, and **PostgreSQL and MariaDB** for the mechanics of databases proven at scale by a very large community.

This does not displace the [Compliance Mandates](#compliance-mandates): openCypher conformance is governed by the specification and the TCK, never by how one implementation happens to behave. Where a reference implementation diverges from the specification, the specification wins.

### Beyond the primary list

The table above is a floor, not a ceiling. **Research and use any other open-source project** that solves a technical problem GoGraph also has, subject to two conditions:

1. It implements or solves a feature that actually exists in GoGraph.
2. It is open source, so its implementation details can be read and **verified empirically in the code** — never taken on faith from documentation.

Reach for whatever fits the problem at hand: for example RocksDB, LevelDB, or SQLite for durable storage and recovery mechanics; Apache Arrow, Parquet, or Velox for columnar layout and encoding; Kùzu, FalkorDB, or Apache AGE for alternative graph-engine designs; the Go standard library and well-regarded Go libraries for idiom and allocation behaviour. Choose by problem, not by fame.

### How prior art feeds decisions

- **It serves four quality axes.** Every insight harvested must make GoGraph a more exemplary implementation in **Performance**, **Efficiency**, **Correctness**, and **Security**. An insight that serves none of these is noise.
- **It makes decisions objective and assertive.** A design choice backed by how two or three mature engines actually solved the same problem is a settled question; an unbacked preference is not. Use prior art to close decisions, not to widen them.
- **It is evidence, not authority.** The [Decision framework — correct → secure → fast](#decision-framework--correct--secure--fast) still ranks the trade-offs, and [Measure to decide](#measure-to-decide) still requires that any claimed win be measured **in GoGraph itself**: a technique that is fast in C++ or on the JVM may lose in Go. Benchmark before adopting, and record the result.
- **Copy where possible; otherwise extract the insight.** Copy or port the code, whole or in part, under the rules in [Copying open-source code](#copying-open-source-code). Where copying is not possible, take the structural idea — the algorithm, the memory layout, the ordering of operations — and implement it idiomatically in Go.
- **Cite what you consulted.** When a reference project influences a non-obvious decision, record which project, which version or commit, and which file or component you read — in the task description, a code comment, or the audit document — exactly as [Sub-Agents (Specialists)](#sub-agents-specialists) requires of specialist findings.
- **Store what outlives the task.** Comparisons and insights of lasting value belong in the [Knowledge Graph](#knowledge-graph), so the project's understanding of the prior art compounds instead of being re-derived each cycle.

### The inspiration protocol

Before designing or implementing any component, **state clearly and objectively what that component is for**. Only then — and always as a function of that objective, the macro objective first — study how the leading or most successful open-source projects solved the same problem, and use that knowledge to take better-informed decisions **for this project**.

Reference projects are treated as **good practice to be analysed**, never as a solution to be adopted without understanding. What is extracted from them is **understanding** — the structure, the algorithm, the reason for the decision, the trade-offs accepted — and, where possible, their code, copied under the rules in [Copying open-source code](#copying-open-source-code).

Follow this sequence for each component:

1. **Define the component's macro objective.** What problem it solves, what role it plays in the project, what guarantees it must offer, and under which constraints (correctness, security, performance, durability, concurrency). Written explicitly and without ambiguity.
2. **Define the micro objectives.** The concrete features and behaviours: inputs and outputs, invariants, edge cases, quality and performance requirements, and acceptance criteria (see [Planning](#planning)).
3. **Record the objectives and the decisions in the Knowledge Graph** (see [Knowledge Graph](#knowledge-graph)), so that they remain queryable and traceable.
4. **Identify the reference projects.** Select the open-source projects that solve the same class of problem with recognised success. Selection criteria: maturity and real adoption, active maintenance, demonstrable engineering quality, documented design, production use, and the utility and trustworthiness of the contribution sought — **not** popularity on its own. The identification must be verified, never presumed (see [Never guess — evidence over assumption](#never-guess--evidence-over-assumption)).
5. **Study the approach in primary sources.** Source code at a concrete version or tag, official documentation, design documents, ADRs, papers, and issue or pull-request discussions — in preference to secondary sources. The aim is to understand **why** the decision was taken, not merely what it was. To study a repository, apply [Token Economy](#token-economy): clone it locally instead of issuing many remote requests.
6. **Analyse the favourable AND the unfavourable aspects.** For each approach, enumerate explicitly:
   - what serves this component's objective, and why;
   - what does **not** serve it, and what problems it would cause here;
   - which trade-offs the approach accepts;
   - what the reference project's premises and context were (scale, language, concurrency model, durability requirements, runtime environment), and **whether those premises hold in this project**;
   - what the reference project **abandoned** over time, and why — negative evidence is frequently the most valuable of all.
7. **Decide for this project.** The decision follows from the objectives defined in steps 1 and 2 and from the [Decision framework — correct → secure → fast](#decision-framework--correct--secure--fast). It is expected to be an **adaptation or a synthesis**: it may combine ideas from several references, or reject them all, provided it is reasoned.
8. **Document the decision.** Record the decision taken, the alternatives considered, the sources consulted, and the reasoning, in a form that can be audited and revisited.
9. **Validate empirically.** When the approach has a measurable impact, measure it **in this project** rather than trusting the reference's claims (see [Measure to decide](#measure-to-decide)).

### Copying open-source code

- **Copying code from an open-source repository is allowed** when its licence is **compatible** with GoGraph's (MIT) and the code is **useful** to GoGraph as a whole or to one of its parts. The copy may be whole files or blocks of code, and may be used as copied.
- **The same applies across languages.** When the source is written in another language, its functionality, concept or solution may be ported, translated or reimplemented in Go under exactly the same rules: compatible licence, useful to GoGraph, free to evolve, licence notice and attribution kept.
- **The Go ecosystem is a source too.** Code from any Go module with a compatible licence may be copied whole or in part when it benefits GoGraph or one of its features. It is already Go, so the only work needed is adapting it to this project's conventions and mandates. Search for candidate modules and packages on <https://pkg.go.dev>, which shows each one's licence, version, and importers. Confirm the licence in the module's own repository at the version you copy from.
- **The copied or ported code becomes GoGraph code.** It evolves with the project like any other code — adapted, refactored, optimised, or rewritten. Preserving the original version is **not** a requirement.
- **Copied code meets the same bar as original code.** It is idiomatic Go, follows this project's conventions, satisfies every [Compliance Mandate](#compliance-mandates), and is tested.
- **Incompatible licences stay forbidden.** Copyleft and source-available code is never copied: Neo4j is GPLv3, MariaDB and InnoDB (MySQL) GPLv2, Memgraph BSL 1.1. From these, only the insight is taken and re-implemented. When compatibility is in doubt, **ask the user** (see [Decision autonomy](#decision-autonomy)), identifying the licence.
- **Licence obligations are honoured.** Keep the copyright and licence notice the source licence requires, in the copied file or in a `THIRD_PARTY_NOTICES` entry, and record the source repository, the commit, and the path.
- **Copying a decision without understanding it is forbidden.** Adopting an approach merely because a reference project uses it is a form of guessing (see [Never guess — evidence over assumption](#never-guess--evidence-over-assumption)). If you cannot explain why it suits this component, do not adopt it — copied or not.
- **Attribution.** Record in the [Knowledge Graph](#knowledge-graph) and in the documentation which source each copied block or inspired decision comes from, for traceability and credit.

### Prior-art safeguards

- **"That is how project X does it" is never, on its own, a justification.** The justification is always this component's objective. Popularity is not fitness.
- **A different context invalidates conclusions.** Compare the premises before comparing the solutions: an approach that is excellent in its own context may be unfit here.
- **Approaches evolve.** Study a concrete version, and verify whether the approach is still in force in the reference project.
- When a reference approach conflicts with this project's specification or objectives, **ask the user** how to proceed (see [Decision autonomy](#decision-autonomy)), presenting the options.

---

## Performance-First Engineering

### Research methodology before any implementation

Before writing a single line of code for any non-trivial component, conduct a **cross-language, cross-paradigm survey** of every known approach. This means:

1. **Survey the academic and engineering literature, and the open-source prior art** — consider how the problem is solved in C, C++, Rust, Java (JVM JIT tricks), Python (CPython/PyPy), and specialised graph databases (Neo4j, DGraph, JanusGraph, TigerGraph). Read the source of the projects listed in [Reference Projects (Open-Source Prior Art)](#reference-projects-open-source-prior-art) that solve the same problem. Extract the structural insight, not the syntax.
2. **Identify the performance ceiling** — determine what the theoretically optimal time and space complexity is for the problem, and whether any real-world implementation reaches it.
3. **Evaluate data structure alternatives** — for every hot-path structure, explicitly compare at least two candidates (e.g., adjacency matrix vs. CSR vs. adjacency list; binary heap vs. Fibonacci heap vs. pairing heap for priority queues) with measured or cited trade-offs.
4. **Translate to idiomatic Go** — implement the winning approach using Go idioms: no `interface{}` in hot paths, avoid unnecessary heap allocations, favour value semantics for small structs, use `unsafe` only when justified and documented.

### Go-specific performance mandates

- **Prefer flat, cache-friendly data structures** — a `[]Edge` slice with index arithmetic beats a `map[NodeID][]Edge` in cache-miss-sensitive traversal.
- **Avoid interface dispatch in inner loops** — use concrete types internally; expose interfaces at package boundaries only.
- **Pre-size all slices and maps** — always pass a capacity hint when the upper bound is knowable.
- **Use `sync.Pool` for ephemeral allocations** — priority queues, visited sets, and path buffers that are created per query must be pooled.
- **Benchmark before and after every structural change** — use `go test -bench=. -benchmem -count=5` and compare with `benchstat`. A change that regresses allocations/op or ns/op without a documented justification must not be merged.
- **Profile with `pprof`** — CPU and heap profiles must be checked for any algorithm operating on graphs with more than 10k nodes.

### Idiomatic Go requirements

- **Error handling** — return `(T, error)`; never panic on recoverable conditions; never swallow errors.
- **Generics** — use type parameters (`[N comparable, W constraints.Ordered]`) for node IDs and edge weights so the library is not tied to `int64`/`float64`.
- **Concurrency** — prefer channels for coordination between goroutines; use `sync.RWMutex` for shared graph state; document every exported type's concurrency contract.
- **Package naming** — single-word, lowercase, no underscores; package names must not stutter with their exported identifiers (`graph.Graph` is acceptable; `graph.GraphGraph` is not).
- **Tests** — table-driven tests with `t.Run`; property-based tests with `testing/quick` or `pgregory.net/rapid` for algorithms where invariants can be expressed generically.
- **Test layers** — every test belongs to one of three layers:
  - `short` — the default; runs on `go test ./...` with no tags. Run the tests of the code a change touches on every change; the whole layer runs via `make ci` only when the user requests it (see [Tests and validation](#concrete-applications)). The per-package cost budget, the ceilings that are enforced, and the measured exceptions are specified in [`docs/test-layers.md`](docs/test-layers.md) and are deliberately **not** restated here: this file carried its own copy of the number and the two drifted apart.
  - `soak` — minutes-long workloads. Activated by the `soak` build tag or by setting `SOAK_FULL=1`. The pre-existing `stress` and `soakfull` build tags are considered part of the soak family.
  - `nightly` — hours-long workloads. Activated by the `nightly` build tag or by setting `GOGRAPH_NIGHTLY=1`; implies soak.

  Prefer compile-time gating with a `//go:build soak` or `//go:build nightly` header on a dedicated file; when that is impractical, call `github.com/FlavioCFOliveira/GoGraph/internal/testlayers.RequireSoak(t)` or `RequireNightly(t)` at the top of the test body. The full specification, including sample invocations and the helpers' API, lives in [`docs/test-layers.md`](docs/test-layers.md).

  The production-readiness test battery — shape generators, invariant checkers, fault-injection packages, dataset loaders, and the add-new-shape recipe — is documented in [`docs/test-battery.md`](docs/test-battery.md).

---

## Reliability and Concurrency Mandates

This module must operate **without failure under sustained high load and high concurrency**. Every component — public or internal — must satisfy the following non-negotiable contract.

### Correctness under concurrency

- **Zero data races.** The tests of the changed code run with `-race` on every change; `go test -race ./...` runs via `make ci` when the user requests it. A change with a reported race must not be merged.
- **Explicit concurrency contract.** Every exported type carries a godoc clause stating whether it is safe for concurrent use, and if so under which operations. Ambiguity is a defect.
- **No hidden global state.** Package-level mutable variables are forbidden outside of carefully reviewed registries; every shared resource is passed explicitly.
- **Context-aware blocking.** Every public API that may block on I/O, a channel, a lock, or a long computation accepts a `context.Context` and honours cancellation and deadlines.

### Robustness under load

- **Bounded resources.** No unbounded queues, no unbounded goroutine spawn, no unbounded caches. Every queue, pool, semaphore, and cache declares an explicit upper bound surfaced in its constructor.
- **Backpressure, never panic.** When a downstream is saturated, callers either receive a typed error or block on a bounded channel; the library must never crash, deadlock, or silently drop work.
- **No goroutine leaks.** Every goroutine spawned by the library has a defined lifecycle and is terminated on `Close`/`Shutdown`/context cancellation. Verified via `go.uber.org/goleak` in test teardown for every package that spawns goroutines.
- **Graceful degradation.** Under memory pressure or saturation, the library degrades predictably (slower, fewer concurrent operations) rather than failing catastrophically.

### Performance under contention

- **Lock contention budget.** Hot paths must not hold a global lock. Use sharded structures (`hash(NodeID) mod N` shards), lock-free atomics, or copy-on-write snapshots. Any new global mutex requires explicit justification in code review.
- **Readers do not block writers and vice versa where avoidable.** Prefer `atomic.Pointer[Snapshot]` swap patterns for read-heavy workloads; use RW-mutexes only when a fully lock-free design is impractical.
- **Lock-free read paths on immutable structures.** Traversal of an immutable CSR snapshot must require zero synchronisation primitives in the hot loop.
- **Fair scheduling.** Long-running operations yield (`runtime.Gosched` or chunked work) to keep latency tails bounded for concurrent short queries.

### Failure handling

- **Fail-stop, never fail-silent.** Errors are returned, logged, and counted via metrics. Corrupted state triggers a clean shutdown via a sentinel error rather than continuing with silent inconsistency.
- **Defensive validation at boundaries only.** Internal code trusts its callers; external inputs are validated once at the public API boundary and never again.
- **Recoverable panics are forbidden.** The library does not `recover()` to hide bugs; panics indicate programmer error and must surface immediately. Exception: goroutines that the library owns may recover **only** to log the panic, record it as a metric, and terminate cleanly.
- **Crash safety.** Any persistent state survives `kill -9` mid-write. Verified by deterministic crash-injection tests (Sprint 3 acceptance criterion).

### Observability

- **Every long-lived goroutine is observable.** Name (via `pprof.SetGoroutineLabels`), lifecycle metrics (started, running, exited), and recent activity timestamp.
- **Every cache, pool, and bounded queue exports utilisation metrics.** Size, capacity, hit ratio, eviction count, blocked-acquire count.
- **Latency histograms on every public blocking API.** Prometheus exposition format, with consistent label names across the module.
- **Race-detector and `goleak` integration in the local gate.** Both run with the targeted tests of a change and under `make ci` (`go test -race ./...`) when the user requests it; a reported race or leak must not be merged.

### Acceptance gates

- **Soak test (periodic reliability exercise; not a release gate).** A multi-hour mixed-workload run under `GODEBUG=gctrace=1` should show zero growth in heap, file descriptors, and goroutine count after warm-up. Run it periodically — and ideally before a major release — but it does **not** block a release.
- **Concurrency stress test in the local gate.** A short variant of the soak workload runs as part of the race-enabled short test layer (`make ci`) when the user requests it, and when a change touches the code it exercises. It gates on correctness (no race, no deadlock, no lost or phantom write), never on its timing.
- **Load-test report alongside benchmarks.** Each release ships latency and throughput numbers at multiple concurrency levels (1, 8, 64, 256, 1024 goroutines), recorded in `docs/benchmarks/`.

---

## Sub-Agents (Specialists)

Your working team comprises **all available sub-agents** — global, user, and project. Use them collaboratively and complementarily, one at a time, so that every piece of work is completed with the greatest possible confidence, effectiveness, and assertiveness, each specialist contributing its expertise within the objective it is given. The specialists in the table below **must be actively consulted** to maximise output quality — do not implement a component in isolation when a relevant specialist can provide material input — but treat the table as the key specialists, not the limit of the team.

| Agent | When to invoke |
|---|---|
| `graph-theory-expert` | Graph model selection, algorithm correctness, complexity analysis, data structure trade-offs for graphs specifically. Consult **before** choosing any algorithm or graph representation. |
| `go-developer` | Go implementation, idiomatic patterns, module structure, Go toolchain. The primary implementation agent. |
| `rust-elite-developer` | Cross-language performance insight: zero-copy patterns, arena allocation, SIMD, lock-free structures. Translate findings to Go. |
| `rust-perf-engineer` | Hot-path profiling methodology, cache behaviour, concurrency bottleneck diagnosis. Apply findings to Go benchmarks. |
| `Plan` | Architectural decisions before any sprint begins. Use for evaluating alternative designs when the stakes are high. |

### Every task is developed under a specialist sub-agent

**Every piece of work in this project is developed under the isolation of a
sub-agent, and never by the coordinating agent directly** — a task, a batch, an
analysis, an evaluation, an audit, a documentation pass. The specialist is chosen
as the best available match for the objectives that work must achieve. This is
not a preference about who types: it keeps each task's exploration, dead ends,
and file churn out of the coordinating context, so the coordinator retains the
judgement to verify the result instead of having spent itself producing it.

**Exactly one sub-agent runs at a time**, alongside the main conversation; never
a second one concurrently. Use as many sub-agents as the objective needs — **in
series, never in parallel**: each one finishes before the next starts.

**The only exception is the user's explicit prior authorisation**, granted for a
named task. That authorisation is **automatically revoked when that task ends**,
and never carries over to the next task.

**Choosing the specialist.** Pick the available sub-agent whose expertise matches
the work the task actually consists of. That match is read from **two** sources,
and both are mandatory:

- **The task** — its title, its objective, its functional, technical and
  acceptance criteria, and above all its **comment log**. The comments are the
  brief; the fields alone are not. A task whose fields describe a version
  upgrade while its comments record that the upgrade already happened and the
  decision was reversed will send the wrong specialist after the wrong problem.
- **The sprint the task sits in** — its title, its description, and its comment
  log. The sprint states the macro objective the task serves, and a task
  executed outside that objective is executed wrongly even when its own criteria
  are met.

Read both before choosing, and pass both to the specialist as context. A
specialist that does not know the sprint's purpose cannot tell which of several
correct-looking approaches serves it.

For a **batch** of tasks carried in one iteration, read *every* task in the batch
and choose the single specialist that fits the batch as a whole. If no one
specialist fits all of them, the batch itself is wrong: split it, rather than
splitting the delegation.

**What the coordinator still owns**, and must not delegate:

- reading the task and the sprint, and writing the specialist's brief;
- **verifying the specialist's claims against independent evidence** — a
  specialist's report is a finding to check, not a result to relay;
- the git commits, the `rmp` state transitions, and the task's closing record, each
  through its owning skill (see
  [Skills that own an operation](#skills-that-own-an-operation));
- every decision reserved to the user by [Decision autonomy](#decision-autonomy).

**One specialist per iteration, whether it carries one task or a batch.** When
several tasks of similar scope are batched into one iteration (see
[Development workflow](#development-workflow)), they are delegated **together, to a
single sub-agent** — the one whose expertise best matches the objectives and
requirements of the tasks in the batch — and that agent runs the PLANNING →
IMPLEMENTATION → TESTS loop over the batch as though it were one task.

**Boundaries.** One unit of work at a time, as [Execution](#execution) requires:
two sub-agents never work two different tasks concurrently. Specialists run
concurrently only under the user's explicit prior authorisation for a named task,
and that authorisation lapses when that task ends. When two authorised
specialists could touch the same files, say so in each brief and scope them apart;
concurrent edits to one file by two agents produce a result neither of them
validated.

### Mandatory consultation rules

- **`graph-theory-expert` must be consulted** before finalising the representation of any graph type and before selecting any search or traversal algorithm.
- **`go-developer` must validate** all Go code for idiom conformance before a task is closed.
- **Specialists are consulted in series, never in parallel** — one returns before the next is invoked, however independent their inputs appear. Consulting `graph-theory-expert` on algorithm choice and `go-developer` on the Go implementation are two consecutive invocations, never two concurrent ones.
- **Evaluations and audits obey the same rule**: one at a time. Concurrent execution requires the user's **explicit prior authorisation** for a named task, and that authorisation lapses automatically when that task ends. Plan every evaluation or audit the work needs, then run them in series, starting the next only as one finishes.
- Findings from specialists must be summarised in the task description or in a code comment when they influence a non-obvious design decision.

---

## Common Commands

```bash
# Initialise the module (first time only)
go mod init github.com/FlavioCFOliveira/GoGraph

# Build
go build ./...

# Test all packages (short layer only — the default local run)
go test ./...

# Test all packages — short + soak
go test -tags=soak ./...

# Test all packages — short + soak + nightly
go test -tags=nightly ./...

# Test a single package
go test ./graph/...

# Run a specific test
go test -run TestBFS ./graph/...

# Race detector (always use for concurrent code)
go test -race ./...

# Benchmark
go test -bench=. -benchmem ./...

# Lint (requires golangci-lint)
golangci-lint run ./...

# Format
gofmt -w .
goimports -w .

# Vet
go vet ./...
```

---

## Intended Architecture

The module is organised around three concerns:

| Layer | Responsibility |
|---|---|
| `graph/` | Core types: `Graph`, `Node`, `Edge`, `Weight`. Every stored graph is a directed multigraph; undirected analytics read the `graph/csr` `BuildSymmetric` projection. |
| `search/` | Traversal and path-finding algorithms: BFS, DFS, Dijkstra, A\*, Bellman-Ford. |
| `store/` | Durable, WAL-backed persistence: `store.DB` composed with a write-ahead log, checkpointer, snapshot writer, and crash-recovery replayer (`store/{wal,checkpoint,snapshot,recovery,txn}`). The in-memory engine is `graph/lpg`; `store.DB` adds durability on top of it. |

### Key design rules

- **Interfaces over concrete types** — callers depend on `graph.Graph`, not on an adjacency-list struct, so backends and algorithms remain swappable.
- **Zero-allocation hot paths** — search algorithms must avoid heap allocations in their inner loops; use pre-allocated slices and `sync.Pool` where needed.
- **No global state** — every `Graph` instance is self-contained; concurrent read access must be safe without external locking.
- **Persistence is WAL-backed and crash-safe** — the durable database is `store.DB` (`store/db.go`), a composition of a write-ahead log (`store/wal`), a checkpointer (`store/checkpoint`), a snapshot writer (`store/snapshot`), a crash-recovery replayer (`store/recovery`), and the transaction layer (`store/txn`). There is no single `store.Store` interface and no `store/file` or `store/postgres` adapter: persistence is this fixed composition, not a pluggable backend registry. The in-memory engine (`graph/lpg`) runs without any of it; `store.DB` layers durability on top.

### Algorithm conventions

- Each algorithm lives in its own file inside `search/` (e.g., `search/dijkstra.go`).
- Algorithms accept a `graph.Graph` interface and return a typed result struct (path, distance map, etc.) — never raw `interface{}` or `any`.
- Provide both a simple one-shot function (`ShortestPath(g, src, dst)`) and a stateful struct for repeated queries on the same graph.

---

## Examples

Examples are **not an integral part of the GoGraph module** — the module neither imports nor depends on them. They are **instruments** — **exercise harnesses** and **usage simulators**: their sole role is to exercise GoGraph's features, both individually and in combination, under realistic conditions so that the module's behaviour — both its **correctness** (the assertiveness of its results) and its **performance** (its efficiency in the use of CPU, RAM, and storage) — can be observed and measured. Exercising an example must allow **measurements or observations** to be extracted for **every relevant indicator**, so that the module's **performance, behaviour, and efficiency** can be analysed **completely and objectively**.

### Organisation

- All demonstrative examples live under a single `examples/` folder at the **root** of the project.
- Each example is contained in its **own dedicated sub-folder** under `examples/`, used exclusively for that one example. No example shares a sub-folder with another.
- Each example sub-folder **must** contain a `README.md` that describes, in detail, the example's **scenario**, **objective**, and **purpose** — what real-world situation it models and what it sets out to demonstrate and measure.

### Mandate

Every example must **always** be realistic and a **faithful end-to-end demonstration** of using GoGraph. An example is never a throwaway toy: it is a real simulation of a scenario that, when run, lets us observe GoGraph's behaviour and understand its performance **objectively and empirically**.

Every example serves **three equally important objectives**:

1. **Demonstration** — a didactic, end-to-end illustration of how GoGraph can be used for a given scenario or purpose.
2. **Exercise** — drive the GoGraph features most appropriate to the example's scenario and overall purpose. Exercise the module not only through its most basic features but also through its most advanced ones, including the **combination of multiple features** working together.
3. **Evidence** — enable the objective and explicit collection of evidence while the features are exercised, so that GoGraph can be evaluated clearly along two complementary axes: its **correctness** — the assertiveness of the results it produces — and its **performance** across **all** resource vectors: memory (RAM), CPU, and storage.

### Evidence and tooling

Assess performance empirically, never by intuition: every claim about CPU, RAM, or storage must rest on collected data — the [Measure to decide](#measure-to-decide) principle applied to examples. Exercising an example must yield **measurements or observations** for **every relevant indicator** so that the module's **performance, behaviour, and efficiency** can be analysed **completely and objectively**. Use the tools best suited to the Go technology stack — and any other tool that yields pertinent information — to observe each behaviour in detail and to draw conclusions strictly from that data:

- **CPU and heap profiling** — capture `pprof` profiles (`runtime/pprof`, `net/http/pprof`) to attribute CPU time and allocations to specific call sites, and render them as **flame graphs** (`go tool pprof -http=:0`, or an exported SVG) to read the hot call stacks at a glance.
- **Execution tracing** — capture a `runtime/trace` profile and inspect it with `go tool trace` to observe scheduling, goroutine blocking, GC pauses, and syscall latency over the workload's timeline.
- **Allocations and latency** — drive the exercised paths under `go test -bench=. -benchmem` and compare runs with `benchstat`.
- **Live memory and GC** — sample `runtime.MemStats`, and run under `GODEBUG=gctrace=1` where GC behaviour is relevant, to track resident heap and its growth.
- **Code coverage** — measure which GoGraph code paths an example actually drives: build it with `go build -cover` and collect counters via `GOCOVERDIR`, then report with `go tool covdata percent`/`textfmt` (or `go test -coverprofile` for test-driven paths) and inspect with `go tool cover -html`/`-func`. Coverage reveals what the example does and does not exercise, guiding it towards the untested surface.
- **Storage footprint** — measure the on-disk size of the store directory and how it grows across the workload.

Each example surfaces its measurements as explicit telemetry so the evidence can be inspected and compared run to run.

Because the examples exercise the module under realistic conditions, treat them as a primary means to evaluate GoGraph and to identify **all** opportunities to improve its use of CPU, RAM, and storage. Feed every insight that emerges back into the project (Knowledge Graph, benchmarks under `docs/benchmarks/`, and the `rmp` backlog) so the examples continuously inform the module's evolution.
