package server

import (
	"context"
	"errors"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// FailureCode returns the Neo4j-style dot-delimited error code for err.
// Falls back to "Neo.DatabaseError.General.UnknownError" for unrecognised
// errors. The lookup uses errors.As and errors.Is so wrapped errors are
// matched correctly.
func FailureCode(err error) string {
	if err == nil {
		return "Neo.DatabaseError.General.UnknownError"
	}

	// CALL { … } IN TRANSACTIONS (rmp #3201) is classified before anything its
	// cause could match. A failed batch is never reported as transient: earlier
	// batches are committed, so a retry of the statement would apply them twice.
	// The refusal outside an autocommit statement names the wrong transaction
	// type. Both codes are taken from Neo4j's status list (neo4j/neo4j commit
	// 2994b43b44f35bf6520bd2667ab181bb76a45585,
	// community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java:
	// Statement.ExecutionFailed, DatabaseError, "The database was unable to
	// execute the statement."; Transaction.ForbiddenDueToTransactionType,
	// ClientError, "The transaction is of the wrong type to service the
	// request."). Insight only: Neo4j is GPLv3 and no code is taken.
	var ite *cypher.InTransactionsError
	if errors.As(err, &ite) {
		return "Neo.DatabaseError.Statement.ExecutionFailed"
	}
	if errors.Is(err, cypher.ErrInTransactionsNotAutocommit) {
		return "Neo.ClientError.Transaction.ForbiddenDueToTransactionType"
	}

	// The writes are stored, or may be: no driver may repeat them, whatever the error
	// wraps, a transient one included (rmp #4147). Both codes are DatabaseErrors of the
	// same Status.java (Neo4j 5.26.0): Statement.ExecutionFailed, and
	// Transaction.TransactionCommitFailed, "The database was unable to commit the
	// transaction."
	if errors.Is(err, cypher.ErrCommitted) {
		return codeStored
	}
	if errors.Is(err, cypher.ErrCommitUnknown) {
		return "Neo.DatabaseError.Transaction.TransactionCommitFailed"
	}

	// Context errors first — they wrap common sentinel values.
	if errors.Is(err, context.DeadlineExceeded) {
		return "Neo.ClientError.Transaction.TransactionTimedOut"
	}
	if errors.Is(err, context.Canceled) {
		return "Neo.ClientError.Transaction.Terminated"
	}

	// Paged-engine storage errors (rmp #3471). The table is task 3393 DECISION
	// 4183, verified against neo4j/neo4j 5.26.35
	// community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java
	// (insight only: Neo4j is GPLv3 and no code is taken). Bolt 5.6 and below
	// carry the code only; GQLSTATUS is out of scope.
	//
	// They are tested before every statement-level rule because a storage
	// failure can surface wrapped inside any of them, and the order among them
	// is fixed by task 3433 DECISION 4789:
	//
	//  1. Fail-stop first. A stopped store wraps both [store.ErrStoreUnavailable]
	//     and its cause (a corruption, an I/O failure, a WAL durability failure),
	//     and returns that same error to every later caller; reporting the cause
	//     would hide forever that the database is unavailable. Neo4j answers a
	//     database it has stopped with General.DatabaseUnavailable (Status.java
	//     :655, TransientError).
	//  2. Corruption and I/O failure: General.UnknownError (Status.java:626,
	//     DatabaseError), never retried by a driver. Tested before the transient
	//     resource classes so a permanent fault is never reported as retryable.
	//  3. Resource exhaustion: a page cache with no evictable frame, a full data
	//     device and an undo space at its limit are load-dependent and lose
	//     nothing acknowledged, so a retry can succeed: Request.ResourceExhaustion
	//     (Status.java:100, TransientError).
	//
	// [mvcc.ErrNoUndoStream] (every undo stream busy or its commit-status ring
	// full) is a load-dependent concurrency bound in the same class (sprint 382
	// DECISION 560): a retry succeeds once other transactions end.
	//
	// [undo.ErrUndoSpace] has no row in DECISION 4183; its classification is
	// recorded on task 3471. Neo4j has no undo space. Its nearest mechanism, the
	// DBMS-wide cap on off-heap transaction state
	// (CapacityLimitingBlockAllocatorDecorator, raising General.TransactionMemoryLimit),
	// was rejected because that code's description directs the operator to a
	// memory setting while undo space is disk; ResourceExhaustion keeps it in
	// the class of [store.ErrDiskFull], a storage-space bound, and both codes are
	// TransientError, so the driver's retry decision is the same.
	//
	// The engine-wide and per-statement memory budgets (memtrack.ErrPoolExhausted,
	// memtrack.ErrStatementExceeded) and mvcc.ErrSnapshotTooOld keep their arms
	// below: cypher.ErrMemoryPoolExhausted and cypher.ErrStatementMemoryExceeded
	// are those memtrack sentinels. None of these messages is forwarded to the
	// client: none is a client fault, so [Session.sanitiseErr] replaces it with
	// the generic text and the cause, which can name a file or a page, stays in
	// the server log.
	//
	// A store that the host closed under the server is as unavailable as a stopped one
	// ([lpg.ErrClosed], rmp #4097).
	if errors.Is(err, store.ErrStoreUnavailable) || errors.Is(err, lpg.ErrClosed) {
		return "Neo.TransientError.General.DatabaseUnavailable"
	}
	if errors.Is(err, store.ErrCorruption) || errors.Is(err, store.ErrIOFailure) {
		return "Neo.DatabaseError.General.UnknownError"
	}
	if errors.Is(err, store.ErrCacheExhausted) ||
		errors.Is(err, store.ErrDiskFull) ||
		errors.Is(err, undo.ErrUndoSpace) ||
		errors.Is(err, mvcc.ErrNoUndoStream) {
		return "Neo.TransientError.Request.ResourceExhaustion"
	}
	// Every write slot of the store is held by a transaction that stays open: the
	// limit of concurrent write transactions, whose Neo4j code this is (rmp #4013).
	if errors.Is(err, store.ErrNoWriteSlot) {
		return txQuotaRefusalCode
	}
	// A transaction whose undo would exceed its own size bound
	// ([undo.ErrTxUndoLimit], sprint 382 DECISION 560) is deterministic for
	// the same transaction and data, so it is a CLIENT error the driver must
	// not retry (split the transaction): the code of the per-statement memory
	// bound and of txn.ErrTransactionTooLarge below.
	if errors.Is(err, undo.ErrTxUndoLimit) {
		return "Neo.ClientError.General.TransactionOutOfMemoryError"
	}

	// Auth / session errors from this package.
	if errors.Is(err, ErrAuthFailed) {
		return "Neo.ClientError.Security.Unauthorized"
	}
	if errors.Is(err, ErrInvalidTransition) {
		return "Neo.ClientError.Request.InvalidFormat"
	}

	// Cypher parse errors. Both types are produced by [parser.Parse] and reach
	// the Bolt layer wrapped as "cypher: parse: %w" (cypher/api.go
	// parseAndAnalyse), so errors.As is required to recover them.
	var pe *parser.ParseError
	if errors.As(err, &pe) {
		return "Neo.ClientError.Statement.SyntaxError"
	}
	var se *parser.SemaError
	if errors.As(err, &se) {
		return "Neo.ClientError.Statement.SemanticError"
	}

	// Scope-analysis errors: the engine returns [*sema.SemanticError] raw from
	// Run/RunInTx for a parseable-but-invalid query (e.g. an undefined
	// variable). Its Category field carries the TCK-pinned class — "SyntaxError"
	// or "TypeError" — which maps one-to-one onto the official Neo4j statement
	// codes; anything else falls back to the generic semantic-error code
	// (task #1353).
	var sse *sema.SemanticError
	if errors.As(err, &sse) {
		switch sse.Category {
		case sema.CategorySyntaxError:
			return "Neo.ClientError.Statement.SyntaxError"
		case sema.CategoryTypeError:
			return "Neo.ClientError.Statement.TypeError"
		default:
			return "Neo.ClientError.Statement.SemanticError"
		}
	}

	if code, ok := statementErrorCode(err); ok {
		return code
	}

	// A writing or DDL statement issued inside a read-only transaction (BEGIN
	// with mode="r"). The request is invalid for the transaction's declared
	// access mode — a deterministic client fault — so it maps to Neo4j's
	// official request-invalid code. isClientFaultErr (derived from this
	// function) then forwards the sentinel's own message, which names only the
	// access-mode violation and discloses nothing internal.
	if errors.Is(err, cypher.ErrWriteInReadOnlyTx) {
		return "Neo.ClientError.Request.Invalid"
	}

	// A write transaction that exceeds the store's per-transaction op cap
	// ([txn.ErrTransactionTooLarge], wrapped as "cypher: commit WAL: %w"). The
	// cap is deterministic — retrying the same transaction fails again — so
	// this is a ClientError (split the transaction), not a TransientError. The
	// code is Neo4j's official per-transaction resource-budget code. A commit
	// record too large for the log ([paged.ErrTxTooLarge]) is the same condition.
	if errors.Is(err, txn.ErrTransactionTooLarge) || errors.Is(err, paged.ErrTxTooLarge) {
		return "Neo.ClientError.General.TransactionOutOfMemoryError"
	}

	// A field the durable formats cannot carry ([txn.ErrFieldTooLong], rmp #2819).
	// Every one of those bytes came from the client's own statement and the refusal
	// is deterministic — the same statement fails the same way — so it is a CLIENT
	// fault. isClientFaultErr (derived from this function) then forwards the
	// sentinel's own message, which names the field kind ("node label", "edge
	// property key", "property value"), its length and the cap that was exceeded:
	// no path, no Go type, no server state.
	//
	// The code follows the field KIND (rmp #2942). Both codes were read in Neo4j's
	// own taxonomy, not chosen by appearance: neo4j/neo4j at commit 54a7dcf7
	// (2026-09-14), community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java.
	//
	//   - A TOKEN — a label, a relationship type, a property key, or a schema
	//     identifier — over the 65535-byte uint16 prefix ([txn.ErrTokenTooLong]) is
	//     Schema.TokenLengthError, "A token name, such as a label, relationship type
	//     or property key is too long" (Status.java line 471).
	//   - Any other field — a property value over the snapshot fold cap or the WAL
	//     prefix ([txn.ErrValueTooLong]), or a per-edge-handle label or property
	//     count over the snapshot's per-record cap (the umbrella alone), or a node
	//     with more labels than the store can count ([lpg.ErrTooManyLabels]) — is
	//     Data.DataUnsupportedByStoreFormat, a ClientError described as "some data
	//     added in this transaction is not supported by the store format of this
	//     database" (Status.java line 829). Neo4j has no value-length code of its
	//     own; that description is this refusal exactly.
	//
	// Both used to share Statement.ArgumentError, the code substring('abc', -1)
	// also earns, so a client could not tell an over-long label from a bad
	// function argument.
	if errors.Is(err, txn.ErrTokenTooLong) {
		return "Neo.ClientError.Schema.TokenLengthError"
	}
	if errors.Is(err, txn.ErrFieldTooLong) || errors.Is(err, lpg.ErrTooManyLabels) {
		return "Neo.ClientError.Data.DataUnsupportedByStoreFormat"
	}

	// store/snapshot.ErrFieldTooLong is deliberately NOT mapped (rmp #2827). It is
	// raised by the snapshot writers, which only the checkpointer, bulk import and
	// the offline tools call; neither this package nor package cypher calls a
	// snapshot writer, and store/checkpoint is not in this package's dependency
	// closure, so no statement a Bolt client sends can return it. Every field a
	// commit accepts is already bounded at or below the snapshot's caps by
	// store/txn (tokens at 65535 against a 1 MiB string-table cap; values at the
	// same 1 GiB; per-record counts at the same 1 Mi). If
	// it ever did arrive here it would mean the store accepted data it cannot fold
	// — a server invariant breach, not a client fault — so the DatabaseError
	// fallback, with the message masked, is the correct answer.

	// A DURABILITY failure ([wal.ErrDurabilityFailed], rmp #2306): the write-ahead
	// log could not be made durable, the un-synced suffix was discarded, and the
	// writer is poisoned. It is the exact OPPOSITE of the conflict below and must not
	// be confused with it: retrying cannot help, because the handle is dead and the
	// next attempt fails the same way.
	//
	// Tested BEFORE the conflict so a poisoned commit can never be misread as
	// retriable if the two ever appear wrapped together.
	//
	// # Why DatabaseError and not TransientError
	//
	// The classification is what the driver's retry decision turns on:
	// neo4j-go-driver's IsRetriableTransient tests `classification ==
	// "TransientError"` (github.com/neo4j/neo4j-go-driver/v5 v5.28.4,
	// neo4j/db/errors.go), so a DatabaseError is never retried — which is the required
	// behaviour here. The code stays the generic General.UnknownError rather than a
	// more descriptive one because a better candidate would have to be verified
	// against Neo4j's own Status.java taxonomy, and this task did not read it; naming
	// an unverified code would be worse than a generic one that classifies correctly.
	// TestFailureCode_DurabilityFailureIsNotRetriedByTheRealDriver asks the driver
	// itself rather than asserting the classification.
	if errors.Is(err, wal.ErrDurabilityFailed) {
		return "Neo.DatabaseError.General.UnknownError"
	}

	// An MVCC write-write conflict ([mvcc.ErrSerializationConflict], rmp #2300):
	// the transaction tried to modify an object whose newest version it cannot
	// see. Unlike the cap above this IS worth retrying — a fresh snapshot
	// includes the change it collided with — so it must reach the driver as a
	// code the driver's own retry classifier accepts.
	//
	// # Why this exact code, verified rather than chosen
	//
	// SEMANTICS. neo4j/neo4j (branch master, read 2026-08-03;
	// community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java,
	// enum Transaction) defines Outdated as TransientError with the description
	// "transaction has seen state which has been invalidated by applied
	// updates". That is this rule exactly: the writer's snapshot no longer
	// covers the chain head. DeadlockDetected was rejected — GoGraph never
	// waits, which is the documented reason PostgreSQL's wait-and-re-evaluate
	// shape was not taken (graph/mvcc/conflict.go).
	//
	// RETRIABILITY. github.com/neo4j/neo4j-go-driver/v5 v5.28.4 — the version in
	// go.mod — classifies in neo4j/db/errors.go: IsRetriable calls
	// IsRetriableTransient, which is `classification == "TransientError"`, the
	// second of the code's four dot-separated parts.
	//
	// THE TRAP. That same file's reclassify() runs BEFORE the classification is
	// parsed and rewrites TWO codes out of the family:
	//
	//	Neo.TransientError.Transaction.LockClientStopped -> Neo.ClientError...
	//	Neo.TransientError.Transaction.Terminated        -> Neo.ClientError...
	//
	// So `Neo.TransientError.Transaction.Terminated` — a plausible-looking
	// choice — is silently demoted to a ClientError and is NEVER retried.
	// Outdated is not on that list. TestFailureCode_SerializationConflictIsRetriedByTheRealDriver
	// asks the driver itself, both for this code and for the demoted one, so a
	// future edit to a "nearby" code cannot pass unnoticed.
	if errors.Is(err, mvcc.ErrSerializationConflict) {
		return "Neo.TransientError.Transaction.Outdated"
	}

	// A snapshot revoked by the MVCC retention budget ([mvcc.ErrSnapshotTooOld],
	// rmp #3141, #3156): concurrent writes retained more versions behind this
	// transaction than the budget allows, so its snapshot was invalidated. A
	// retry takes a fresh snapshot and can succeed, so the code must be transient.
	//
	// Source: neo4j/neo4j branch 2025.10, commit 343dcdae9c050c7019eb7afee403e6cdf73debf5,
	// community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java,
	// enum Transaction: Outdated(TransientError, "Transaction has seen state which
	// has been invalidated by applied updates while transaction was active.
	// Transaction may succeed if retried."). Not on the driver's reclassify() list
	// (see the conflict arm above). It arrives wrapped (cypher.ErrStatementPipeline),
	// hence errors.Is.
	if errors.Is(err, mvcc.ErrSnapshotTooOld) {
		return "Neo.TransientError.Transaction.Outdated"
	}

	// Engine-wide memory exhaustion (rmp #3378, #3382): the statement memory pool
	// ([cypher.ErrMemoryPoolExhausted]) or the engine-wide result-byte ceiling
	// ([cypher.ErrGlobalMemoryExceeded]) could not supply a statement's memory.
	// Both are load-dependent — the same statement succeeds once other
	// statements release theirs — so the code is TRANSIENT, which tells a driver
	// to retry. It is Neo4j's code for exactly this condition (neo4j/neo4j commit
	// 2994b43b44f35bf6520bd2667ab181bb76a45585,
	// community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java,
	// enum General: MemoryPoolOutOfMemoryError, TransientError, "The memory pool
	// limit was exceeded. The corresponding setting can be found in the error
	// message"). Insight only: Neo4j is GPLv3 and no code is taken.
	if isMemoryPoolErr(err) {
		return "Neo.TransientError.General.MemoryPoolOutOfMemoryError"
	}
	// One statement over its own memory bound ([cypher.ErrStatementMemoryExceeded],
	// EngineOptions.MaxStatementMemory). Deterministic for the same statement and
	// data, so a CLIENT error the driver must not retry: Neo4j's
	// General.TransactionOutOfMemoryError (same Status.java, ClientError, "The
	// transaction used more memory than was allowed"), the code
	// txn.ErrTransactionTooLarge already maps to below.
	if errors.Is(err, cypher.ErrStatementMemoryExceeded) {
		return "Neo.ClientError.General.TransactionOutOfMemoryError"
	}

	// Resource-limit guards — a query whose result set, buffering aggregator or
	// pipeline-breaking operator would exceed the engine's configured cap. These
	// are client-controllable conditions (a narrower query stays within budget),
	// so they map to the same LimitExceeded code the per-connection in-flight
	// cursor cap uses, rather than to a generic database error.
	if isResourceLimitErr(err) {
		return "Neo.ClientError.General.LimitExceeded"
	}

	// Constraint violations — both UNIQUE and NOT_NULL map to the official
	// Neo4j constraint-validation code (task #1353; previously the
	// non-taxonomy "ConstraintViolationOnCreate").
	var cv *exec.ConstraintViolationError
	if errors.As(err, &cv) {
		return "Neo.ClientError.Schema.ConstraintValidationFailed"
	}

	// The same violation reaching this layer wrapped around the SENTINEL only, with
	// no typed error to recover (rmp #2819). CREATE CONSTRAINT validates the
	// pre-existing data before it registers anything, and its two arms are not
	// symmetric: the UNIQUE arm returns SeedUniqueValues' *ConstraintViolationError,
	// which errors.As above already matches, while the NOT NULL arm builds its
	// refusal with fmt.Errorf around exec.ErrConstraintViolation alone. A presence constraint refused over pre-existing null data
	// therefore fell through to the server-fault code while the identical uniqueness
	// refusal explained itself — an asymmetry no client can predict. Matching the
	// sentinel as well as the type closes it for every wrap shape, and keeps the two
	// constraint kinds answering alike.
	if errors.Is(err, exec.ErrConstraintViolation) {
		return "Neo.ClientError.Schema.ConstraintValidationFailed"
	}

	// Two more refusals of what the statement would store (rmp #3926): DELETE of a
	// node that keeps relationships, whose code Neo4j 5.26.35 confirms, and a value
	// or a node that the schema the host declared on the graph excludes.
	if errors.Is(err, exec.ErrDeleteNodeHasRelationships) ||
		errors.Is(err, schema.ErrTypeMismatch) ||
		errors.Is(err, schema.ErrMissingRequired) ||
		errors.Is(err, schema.ErrUnknownProperty) {
		return "Neo.ClientError.Schema.ConstraintValidationFailed"
	}

	// DROP CONSTRAINT naming a constraint that does not exist (without IF
	// EXISTS) — a deterministic client fault, mapped to Neo4j's official
	// constraint-drop-failed code rather than a generic database error.
	if errors.Is(err, exec.ErrConstraintNotFound) {
		return "Neo.ClientError.Schema.ConstraintDropFailed"
	}

	// CREATE CONSTRAINT naming a constraint whose (kind, label, property) is
	// already registered (without IF NOT EXISTS), or requesting a name already
	// held by a different constraint. Neo4j surfaces these as distinct
	// constraint-schema faults rather than a generic database error.
	if errors.Is(err, exec.ErrConstraintAlreadyExists) {
		return "Neo.ClientError.Schema.ConstraintAlreadyExists"
	}
	if errors.Is(err, exec.ErrConstraintNameConflict) {
		return "Neo.ClientError.Schema.ConstraintWithNameAlreadyExists"
	}

	// Index errors.
	if errors.Is(err, index.ErrIndexExists) {
		return "Neo.ClientError.Schema.IndexAlreadyExists"
	}
	if errors.Is(err, index.ErrIndexNotFound) {
		return "Neo.ClientError.Schema.IndexNotFound"
	}

	// Procedure errors.
	if errors.Is(err, procs.ErrProcNotFound) {
		return "Neo.ClientError.Procedure.ProcedureNotFound"
	}

	return messageErrorCode(err.Error())
}

// messageErrorCode classifies an error by its message msg, for the errors that have
// no type and no sentinel, and returns the code of an internal error for the rest.
func messageErrorCode(msg string) string {
	// Plain (untyped) engine errors that carry a TCK category in their message
	// — e.g. "cypher: SyntaxError.NegativeIntegerArgument: …",
	// "cypher: SemanticError.MergeReadOwnWrites: …",
	// "cypher: ArgumentError.NumberOutOfRange: …" (cypher/api.go builds these
	// with fmt.Errorf, so no type to match). strings.Contains, not HasPrefix,
	// because some are re-wrapped (e.g. under "cypher: build plan: "). The
	// shapes are TCK-pinned, so matching on them is stable (task #1353).
	switch {
	case strings.Contains(msg, "cypher: SyntaxError."):
		return "Neo.ClientError.Statement.SyntaxError"
	case strings.Contains(msg, "cypher: SemanticError."):
		return "Neo.ClientError.Statement.SemanticError"
	case strings.Contains(msg, "cypher: TypeError."):
		return "Neo.ClientError.Statement.TypeError"
	case strings.Contains(msg, "cypher: ArgumentError."):
		return "Neo.ClientError.Statement.ArgumentError"
	case strings.Contains(msg, "cypher: ParameterMissing: "):
		return "Neo.ClientError.Statement.ParameterMissing"
	}

	// Two refusals of a statement that cannot run where or how it was sent (rmp
	// #3926): schema DDL in an explicit transaction, and EXPLAIN or PROFILE of
	// CALL { … } IN TRANSACTIONS. Neither has a type or a sentinel to match. Both
	// reach this layer unwrapped, so the match is on the start of the message,
	// which no text of the client precedes.
	if strings.HasPrefix(msg, "cypher: DDL statement ") {
		return "Neo.ClientError.Transaction.ForbiddenDueToTransactionType"
	}
	if strings.HasPrefix(msg, "cypher: EXPLAIN and PROFILE are not supported ") {
		return "Neo.ClientError.Statement.SyntaxError"
	}

	// Every refusal from the hand-written DDL parser (rmp #2819). CREATE/DROP INDEX
	// and CREATE/DROP CONSTRAINT bypass the ANTLR grammar and are parsed by
	// cypher/ir.ParseDDL, whose errors [cypher.Engine.runDDL] wraps as
	// "cypher: DDL parse: %w" (cypher/api.go). Every one of them refuses the client's
	// own statement TEXT — a composite index or composite constraint, an index or a
	// constraint on a relationship, IS KEY / IS NODE KEY, a reserved or over-long
	// schema identifier, a malformed pattern — so every one of them is a client
	// fault, and SyntaxError is the code this module already gives a parser's refusal
	// of a statement it will not accept ("invalid or unsupported syntax").
	//
	// The WRAP is the classification point because the DDL parser returns plain
	// fmt.Errorf values with no type to match, and that prefix is produced at exactly
	// two call sites in cypher/api.go and nowhere else. The one error that travels
	// under the prefix without coming from the parser — the DDL byte-length guard's
	// *parser.ParseError, from guardDDLLength — is matched by errors.As far above and
	// never reaches here. Tested AFTER the TCK-category switch so a DDL statement
	// that somehow carried a category keeps the more specific code.
	//
	// The forwarded message is static text plus the client's own tokens, so it
	// discloses nothing internal.
	if strings.Contains(msg, "cypher: DDL parse: ") {
		return "Neo.ClientError.Statement.SyntaxError"
	}

	return "Neo.DatabaseError.General.UnknownError"
}

// statementErrorCode classifies the errors of evaluating a statement: an expression, a
// function, a parameter, or a value no property can hold. ok is false for every other
// error.
func statementErrorCode(err error) (code string, ok bool) {
	// An [*expr.EvalError] too, but a limit of the engine refuses the statement.
	if errors.Is(err, expr.ErrRegexTooLarge) {
		return "Neo.ClientError.General.LimitExceeded", true
	}
	// Runtime evaluation errors: [*expr.EvalError] reaches the Bolt layer
	// wrapped by the executor (e.g. "exec: Project item %q eval: %w"). Only the
	// user-condition families are classified; evaluator-internal failures
	// (unsupported expression kinds, missing registries) keep the
	// UnknownError fallback.
	var ee *expr.EvalError
	if errors.As(err, &ee) {
		if code, ok := evalErrorCode(ee); ok {
			return code, true
		}
	}

	// A built-in function called with a value of the wrong type
	// ([*funcs.TypeError]) or with the wrong number of arguments
	// ([*funcs.ArityError]): the statement is at fault (rmp #3926). The codes are
	// those Neo4j 5.26.35 answers with; it counts the arguments when it compiles,
	// hence the SyntaxError. The message names the function, the argument and the
	// kinds.
	var fte *funcs.TypeError
	if errors.As(err, &fte) {
		return "Neo.ClientError.Statement.TypeError", true
	}
	var fae *funcs.ArityError
	if errors.As(err, &fae) {
		return "Neo.ClientError.Statement.SyntaxError", true
	}

	// A statement run without one of its parameters, or with a parameter of a kind
	// its use excludes (rmp #3926).
	var epm *sema.ErrParamMissing
	if errors.As(err, &epm) {
		return "Neo.ClientError.Statement.ParameterMissing", true
	}
	var pte *sema.ParamTypeError
	if errors.As(err, &pte) {
		return "Neo.ClientError.Statement.TypeError", true
	}

	// An unsupported parameter type ([cypher.ErrUnsupportedParamType], wrapped
	// by [cypher.BindParams] as "cypher: BindParams: key %q: …"). The request
	// carried a value the engine cannot bind — a CLIENT fault — so it maps to
	// the official Neo4j type-error code rather than falling through to the
	// server-fault UnknownError. isClientFaultErr (derived from this function)
	// then forwards the message, which names only the offending Go type and
	// discloses nothing internal (task #1435).
	if errors.Is(err, cypher.ErrUnsupportedParamType) {
		return "Neo.ClientError.Statement.TypeError", true
	}

	// A value the statement tried to store as a property that is not a property
	// type — a map, a nested list, a list with a null element, a node, a
	// relationship or a path (TCK Set1 [10]: "TypeError: InvalidPropertyType").
	// The value came from the client's own statement or parameters and the
	// refusal is deterministic, so it is a CLIENT fault: it used to match no rule
	// and reached the driver as the server-fault General.UnknownError with the
	// internal-error text (rmp #2957). Statement.TypeError is the code the TCK
	// class names. isClientFaultErr (derived from this function) then forwards
	// the message, which names the refused kind and the client's own SET target
	// and key: no Go type, no path, no server state.
	if isInvalidPropertyTypeErr(err) {
		return "Neo.ClientError.Statement.TypeError", true
	}

	// A date or time outside the years a property can hold (rmp #3926). A value that
	// cannot be read back is a corruption, classified above.
	if errors.Is(err, lpg.ErrInvalidTemporal) {
		return "Neo.ClientError.Statement.ArgumentError", true
	}
	return "", false
}

// evalErrorCode classifies a runtime [*expr.EvalError] into a Neo4j status
// code. The evaluator exposes no structured kind, only a message whose
// leading token is the TCK-pinned error detail (e.g. "InvalidArgumentType:",
// "EntityNotFound:"), so the match is on those real, test-pinned prefixes.
// ok is false for evaluator messages that do not describe a user condition;
// the caller keeps its internal-error fallback for them.
func evalErrorCode(ee *expr.EvalError) (code string, ok bool) {
	switch {
	case strings.HasPrefix(ee.Msg, "InvalidArgumentType:"),
		strings.HasPrefix(ee.Msg, "TypeError:"),
		strings.HasPrefix(ee.Msg, "MapElementAccessByNonString:"),
		strings.HasPrefix(ee.Msg, "incompatible types for comparison"):
		return "Neo.ClientError.Statement.TypeError", true
	case strings.HasPrefix(ee.Msg, "EntityNotFound:"):
		return "Neo.ClientError.Statement.EntityNotFound", true
	case strings.HasPrefix(ee.Msg, "ArgumentError:"):
		return "Neo.ClientError.Statement.ArgumentError", true
	// Runtime arithmetic faults are deterministic client conditions, not server
	// faults: integer divide/modulo by zero ("ArithmeticError:") and overflow
	// ("ArithmeticOverflow:") both map to ArithmeticError so the real message is
	// forwarded rather than replaced with generic internal-error text (#1765, #1766).
	case strings.HasPrefix(ee.Msg, "ArithmeticError:"),
		strings.HasPrefix(ee.Msg, "ArithmeticOverflow:"):
		return "Neo.ClientError.Statement.ArithmeticError", true
	}
	return "", false
}

// invalidPropertyTypeTag is the TCK detail every InvalidPropertyType refusal
// carries in its message.
const invalidPropertyTypeTag = "InvalidPropertyType: "

// isInvalidPropertyTypeErr reports whether err is an InvalidPropertyType
// refusal from a write path: one of the exec sentinels, or one of the plain
// errors cypher and exec build around the TCK detail with fmt.Errorf, which
// carry no type to match. Those message shapes are TCK-pinned (Set1 [10]), so
// matching the detail is stable, as it is for the TCK categories in
// [FailureCode].
func isInvalidPropertyTypeErr(err error) bool {
	return errors.Is(err, exec.ErrNestedPropertyValue) ||
		errors.Is(err, exec.ErrNullListElement) ||
		errors.Is(err, exec.ErrEntityPropertyValue) ||
		errors.Is(err, exec.ErrUnsupportedPropertyValue) ||
		strings.Contains(err.Error(), invalidPropertyTypeTag)
}

// isClientFaultErr reports whether err describes a condition caused by the
// client's own request — a syntax/semantic/type error, a constraint violation, a
// resource cap, an index/procedure misuse, a DDL statement the parser will not
// accept, a field too long for the durable formats — whose message is the
// client's own diagnostic rather than internal server state. It derives from
// [FailureCode] so the status-code classification and [Session.sanitiseErr]'s
// message-forwarding decision can never diverge: every Neo.ClientError.* code
// except the Security family is client-fault. Security errors are excluded
// because the genuine cause of an authentication failure must not be
// disclosed to an unauthenticated peer.
func isClientFaultErr(err error) bool {
	code := FailureCode(err)
	return strings.HasPrefix(code, "Neo.ClientError.") &&
		!strings.HasPrefix(code, "Neo.ClientError.Security.")
}

// isAuthRefusal reports whether err refuses the credentials, and is not a fault of the
// [AuthHandler].
func isAuthRefusal(err error) bool {
	return errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrSchemeUnknown)
}

// isMemoryPoolErr reports whether the memory that all statements share did not suffice: the
// statement pool, or the engine-wide ceiling of result bytes.
func isMemoryPoolErr(err error) bool {
	return errors.Is(err, cypher.ErrMemoryPoolExhausted) || errors.Is(err, cypher.ErrGlobalMemoryExceeded)
}

// isResourceLimitErr reports whether err is one of the engine's per-query
// bounded-resource guards: the result-row cap ([cypher.ErrResultRowsExceeded]),
// the aggregate-byte budget ([cypher.ErrResultBytesExceeded]), a buffering
// aggregator's per-group element budget ([funcs.ErrCollectItemsExceeded]), an
// aggregate DISTINCT set's cap ([cypher.ErrAggregateDistinctMemoryExceeded]), or
// the memory cap of a pipeline-breaking operator or a projected row
// ([exec.ErrSortMemoryExceeded], [exec.ErrDistinctMemoryExceeded],
// [exec.ErrEagerMemoryExceeded], [exec.ErrAggMemoryExceeded],
// [exec.ErrHashJoinMemoryExceeded], [exec.ErrProjectionRowTooLarge]; rmp #3382),
// or the step cap of a variable-length pattern ([exec.ErrVarLenCapExceeded]).
// The last one is a result value nested deeper than PackStream carries
// ([packstream.ErrNestingTooDeep], rmp #4067), met when its row is encoded. All others are tripped while the statement executes, before any surplus rows reach
// the Bolt stream, so the server rejects the query cleanly rather than letting
// it exhaust memory.
//
// It is the single source of truth for classifying these errors: [FailureCode]
// uses it to pick the LimitExceeded code, which in turn makes
// [Session.sanitiseErr] (via [isClientFaultErr]) forward the cap's own message
// to the client verbatim (the messages name the limit and disclose nothing
// sensitive) instead of replacing it with the generic internal-error text.
func isResourceLimitErr(err error) bool {
	return errors.Is(err, cypher.ErrResultRowsExceeded) ||
		errors.Is(err, cypher.ErrResultBytesExceeded) ||
		errors.Is(err, funcs.ErrCollectItemsExceeded) ||
		errors.Is(err, cypher.ErrAggregateDistinctMemoryExceeded) ||
		errors.Is(err, exec.ErrSortMemoryExceeded) ||
		errors.Is(err, exec.ErrDistinctMemoryExceeded) ||
		errors.Is(err, exec.ErrEagerMemoryExceeded) ||
		errors.Is(err, exec.ErrAggMemoryExceeded) ||
		errors.Is(err, exec.ErrHashJoinMemoryExceeded) ||
		errors.Is(err, exec.ErrProjectionRowTooLarge) ||
		errors.Is(err, exec.ErrVarLenCapExceeded) ||
		errors.Is(err, packstream.ErrNestingTooDeep)
}

// txQuotaRefusalCode is the Bolt failure code for a BEGIN refused because the
// principal is at its open-transaction cap ([Options.MaxOpenTxPerPrincipal]), and
// for a write refused because every write slot of the store is held
// ([store.ErrNoWriteSlot]).
//
// It is Neo4j's own code for precisely this condition — "unable to start new
// transaction since the maximum number of concurrently executing transactions is
// reached" — and it is TRANSIENT, which is what tells a driver the request may be
// retried.
//
// It replaced Neo.ClientError.General.LimitExceeded (rmp #2561), which was wrong
// twice over: that code does not appear in Neo4j's status codes at all, and its
// ClientError class instructs a driver NOT to retry, while a cap frees itself as
// soon as another of the principal's transactions closes, making a retry exactly
// the right response.
//
// The per-connection in-flight CURSOR cap still uses LimitExceeded. That is a
// different limit, reached inside a single transaction, and it was not part of
// this change.
const txQuotaRefusalCode = "Neo.TransientError.Transaction.MaximumTransactionLimitReached"
