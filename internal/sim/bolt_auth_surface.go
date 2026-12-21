package sim

// bolt_auth_surface.go — the Bolt authentication surface under simulation
// (rmp #2481).
//
// # The gap this closes
//
// Every SimServer in the harness was built with
// [github.com/FlavioCFOliveira/GoGraph/bolt/server.NoAuthHandler], a handler that
// admits every client by construction. So the credential surface was driven by no
// DST scenario at all: a wrong password was never presented, LOGOFF was never
// sent, re-authentication never happened, and the no-statement-without-LOGON
// invariant — the CWE-306 gate that `bolt/server/session.go` enforces on RUN,
// BEGIN, COMMIT, ROLLBACK and ROUTE — had no wire-level oracle. Worse, an
// assertion made against NoAuthHandler is not merely weak, it is vacuous: it
// would be asserting the absence of a check nobody installed.
//
// This scenario therefore builds its server with a REAL validator
// ([NewSimServerAuth] + BasicAuthHandler over
// [github.com/FlavioCFOliveira/GoGraph/bolt/server.ConstantTimeValidate]) and
// drives the whole surface over the genuine wire in lock-step.
//
// # The oracle: the store is the witness, not the reply
//
// A refusal that is only observed as a FAILURE message proves the server SAID no.
// It does not prove nothing happened. The load-bearing oracle here is therefore
// the store: the server is backed by a real [SimStore] — the paged engine over a
// [SimDisk] — and every arm is bracketed between two readings of
// [simCommitCounters], the store's published-commit count and its MVCC clock
// (sprint 382 decision D569), and of [simAbortCount], its writer-rollback count.
// A refused arm must publish no commit, must advance the clock by exactly the
// writer rollbacks it caused — the paged engine ticks the clock once per writer
// rollback (docs/isolation-design.md §8 step 3), so an arm that staged a write
// before its refusal moves the clock by one and the abort count by one — and the
// sentinel node its statement would have created must be absent from the graph,
// live and after a crash and recovery. The write-ahead
// log is not the observable: the paged engine logs uncommitted changes and
// rollback compensation records, so the log may grow for a refused transaction.
//
// That oracle is worthless unless the counter can move, so two arms are ADMIT
// arms: an honest authenticated write, and a write after re-authenticating
// following LOGOFF. Both must publish a commit. This is the
// assert-something-was-seen discipline: the same instrument that reports "no
// commit published" is shown, in the same run, reporting commits published.
//
// # Both authentication entry points
//
// The credentials ride on different messages depending on the negotiated
// version, and the two are separate code paths in the server (`handleHello`
// authenticates inline, `handleLogon` authenticates deferred). Covering one would
// leave half the surface untested, so the wrong-password probe runs twice: once
// on a negotiated 5.6 (LOGON) and once on a negotiated 4.4 (HELLO).

import (
	"context"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// Bolt failure codes the auth surface must produce. They are spelled out here so
// the oracle asserts the EXACT code a driver sees, not merely "some failure":
// mapping an unknown scheme onto Unauthorized (or a de-authorised RUN onto a
// security code) would change what a client is told and is a defect the
// generic-failure assertion would miss.
const (
	// authCodeUnauthorized is returned for a credential that does not validate.
	authCodeUnauthorized = "Neo.ClientError.Security.Unauthorized"
	// authCodeProviderFailed is returned for an auth scheme the handler does not
	// implement.
	authCodeProviderFailed = "Neo.ClientError.Security.AuthProviderFailed"
	// authCodeRequestInvalid is returned by the session's illegal-transition path,
	// which is what the unauthenticated RUN/BEGIN/COMMIT/ROLLBACK gates use.
	authCodeRequestInvalid = "Neo.ClientError.Request.Invalid"
)

// simAuthUnknownScheme is a scheme no handler in the module implements, so
// BasicAuthHandler must answer [server.ErrSchemeUnknown] rather than treating it
// as a bad password.
const simAuthUnknownScheme = "kerberos"

// authHonestLabel is the label the ADMIT arms write under. It is distinct from
// [abuseGhostLabel] so the oracle can tell "the write that must never happen"
// from "the write that proves the instrument works" by label alone.
const authHonestLabel = "AuthHonest"

// boltAuthCreate builds the write statement an arm attempts under the given
// label, parameterised by name so each arm writes a distinguishable node.
func boltAuthCreate(label, name string) string {
	return fmt.Sprintf("CREATE (:%s {name: %q})", label, name)
}

// BoltAuthArm is one probe of the authentication surface: what it did, whether
// the server admitted it, the failure code it was told, and the commit counters
// bracketing it.
type BoltAuthArm struct {
	// Name identifies the arm in a violation message.
	Name string
	// WantCode is the failure code a REFUSE arm must be told. It is empty for an
	// ADMIT arm.
	WantCode string
	// GotCode is the failure code actually received ("" when none was).
	GotCode string
	// Detail carries any harness-level note (e.g. the connection closed before a
	// reply, which is an acceptable refusal shape for a terminated session).
	Detail string
	// GotMessage is the FAILURE's message text, and WantStateInMessage the session
	// state the refusal must name.
	//
	// They exist because the authentication gate and the state-machine gate return
	// the SAME code — failTransition's Neo.ClientError.Request.Invalid — so a code
	// match cannot tell which one refused. That matters: if LOGOFF's target state
	// regressed (state.go's TX_READY/READY cases), commit-after-logoff would be
	// refused by the STATE check one line above the auth check, the arm would still
	// see Request.Invalid, and the CWE-306 gate would be untested while the
	// scenario stayed green. failTransition reports the ORIGIN state in its
	// message, which is exactly the discriminator: a refusal by the auth gate names
	// the LEGAL state the session was in (READY / TX_READY), a refusal by the state
	// gate names FAILED or the wrong state. An empty WantStateInMessage waives the
	// check for arms whose refusal is not a failTransition (a credential rejection).
	GotMessage         string
	WantStateInMessage string
	// CommitsBefore/CommitsAfter bracket the arm with the store's published-commit count ([simCommitCounters]).
	CommitsBefore, CommitsAfter uint64
	// ClockBefore/ClockAfter bracket the arm with the MVCC clock's read timestamp ([simCommitCounters]).
	ClockBefore, ClockAfter uint64
	// AbortsBefore/AbortsAfter bracket the arm with the store's writer-rollback count ([simAbortCount]).
	AbortsBefore, AbortsAfter uint64
	// Admit records the arm's INTENT: true when the server is expected to accept
	// the operation and append to the WAL, false when it must refuse it and
	// append nothing.
	Admit bool
	// Accepted records what actually happened: the server answered SUCCESS to the
	// arm's decisive message.
	Accepted bool
}

// commitsPublished reports how many commits the store published during the arm. The receiver is a
// pointer because a BoltAuthArm is 152 bytes and these are called per arm in the
// adjudicator and the renderer.
func (a *BoltAuthArm) commitsPublished() uint64 { return a.CommitsAfter - a.CommitsBefore }

// clockAdvance reports how far the MVCC clock advanced during the arm.
func (a *BoltAuthArm) clockAdvance() uint64 { return a.ClockAfter - a.ClockBefore }

// rollbacks reports how many writer transactions the store rolled back during the arm.
func (a *BoltAuthArm) rollbacks() uint64 { return a.AbortsAfter - a.AbortsBefore }

// BoltAuthEvidence is everything one [RunBoltAuthSurface] observed. It is a plain
// value so the checkers are pure functions of it — which is what lets a test
// perturb one field and prove the corresponding check fires.
type BoltAuthEvidence struct {
	// Arms are the probes in the order they ran.
	Arms []BoltAuthArm
	// GhostNodes is how many nodes carrying [abuseGhostLabel] exist at the end:
	// the count of writes that a de-authorised or unauthenticated session managed
	// to apply. It must be zero.
	GhostNodes int
	// HonestNodes is how many nodes carrying [authHonestLabel] exist at the end:
	// the writes the properly authenticated arms committed. It must equal the
	// number of ADMIT arms, which is what proves the harness could write at all.
	HonestNodes int
	// RecoveredGhosts / RecoveredHonest are the same two censuses taken after a
	// crash and a real WAL replay, so a frame that was appended but not yet
	// visible in the live engine cannot hide from the oracle.
	RecoveredGhosts int
	RecoveredHonest int
	// Seed is the seed the run was built from.
	Seed uint64
}

// boltAuthValidator is the handler the scenario's server authenticates through:
// exactly one principal and one password, compared in constant time.
func boltAuthValidator() server.AuthHandler {
	return server.BasicAuthHandler{
		Validate: server.ConstantTimeValidate(simAuthPrincipal, simAuthPassword),
	}
}

// boltAuthSeedMix decorrelates the SimDisk sub-seed from the scenario seed, so
// the disk's fault draw stream is independent of anything else derived from it.
const boltAuthSeedMix = 0xA1_7B_0C_5E

// RunBoltAuthSurface drives the whole authentication surface once against a
// WAL-backed server whose AuthHandler validates credentials, and returns the
// evidence. It is bit-reproducible from seed: every arm is a fixed lock-step
// script on its own connection, and the only seeded component is the SimDisk the
// WAL lives on.
//
// The returned error is reserved for harness failures (the store would not open,
// the listener refused a dial); a refused credential or a rejected statement is
// EVIDENCE, not an error.
func RunBoltAuthSurface(ctx context.Context, seed uint64) (BoltAuthEvidence, error) {
	disk := NewSimDisk(NewSeed(seed^boltAuthSeedMix), 0) // faultRate 0: this scenario faults nothing
	cfg := durableStoreConfig()

	st, err := OpenSimStore(disk, cfg)
	if err != nil {
		return BoltAuthEvidence{}, fmt.Errorf("sim: bolt-auth open store: %w", err)
	}
	srv, err := NewSimServerAuth(st.Engine(), clock.Real(), boltAuthValidator())
	if err != nil {
		_ = st.Close()
		return BoltAuthEvidence{}, fmt.Errorf("sim: bolt-auth server: %w", err)
	}

	ev := BoltAuthEvidence{Seed: seed}
	runner := &boltAuthRunner{srv: srv, st: st, ev: &ev}
	if err := runner.driveAll(ctx); err != nil {
		_ = srv.Close()
		st.Crash()
		return BoltAuthEvidence{}, err
	}

	// Census the live engine before tearing anything down.
	ghosts, honest, err := boltAuthCensus(ctx, srv)
	if err != nil {
		_ = srv.Close()
		st.Crash()
		return BoltAuthEvidence{}, err
	}
	ev.GhostNodes, ev.HonestNodes = ghosts, honest

	// Then crash (drop the engine, keep the SimDisk image) and reopen through
	// real recovery. A gate that leaked a frame into the WAL without making it
	// visible in the live engine would be invisible to the live census and
	// surface only here.
	_ = srv.Close()
	st.Crash()

	st2, err := OpenSimStore(disk, cfg)
	if err != nil {
		return BoltAuthEvidence{}, fmt.Errorf("sim: bolt-auth reopen: %w", err)
	}
	defer func() { _ = st2.Close() }()
	rGhosts, rHonest, err := boltAuthCensusEngine(ctx, st2)
	if err != nil {
		return BoltAuthEvidence{}, err
	}
	ev.RecoveredGhosts, ev.RecoveredHonest = rGhosts, rHonest
	return ev, nil
}

// boltAuthRunner threads the server, the store and the accumulating evidence
// through the arms. It exists so each arm is a short method that brackets itself
// with the commit counters and cannot forget to.
type boltAuthRunner struct {
	srv *SimServer
	st  *SimStore
	ev  *BoltAuthEvidence
}

// commitCounters reads the store's published-commit count and MVCC clock
// ([simCommitCounters]).
func (r *boltAuthRunner) commitCounters() (commits, readTS uint64) {
	return simCommitCounters(r.st)
}

// arm runs one probe, bracketing it between two readings of the commit counters and
// appending the result to the evidence. body reports whether the server accepted
// the arm's decisive message, plus the failure code it was told and any note.
func (r *boltAuthRunner) arm(name, wantCode, wantState string, admit bool, body func() (accepted bool, code, message, detail string, err error)) error {
	a := BoltAuthArm{Name: name, WantCode: wantCode, WantStateInMessage: wantState, Admit: admit}
	a.CommitsBefore, a.ClockBefore = r.commitCounters()
	a.AbortsBefore = simAbortCount(r.st)
	accepted, code, message, detail, err := body()
	if err != nil {
		return fmt.Errorf("sim: bolt-auth arm %q: %w", name, err)
	}
	a.CommitsAfter, a.ClockAfter = r.commitCounters()
	a.AbortsAfter = simAbortCount(r.st)
	a.Accepted, a.GotCode, a.GotMessage, a.Detail = accepted, code, message, detail
	r.ev.Arms = append(r.ev.Arms, a)
	return nil
}

// driveAll runs every arm in a fixed order. REFUSE arms come first so any frame
// they leaked is attributed to them and not masked by a later honest write.
func (r *boltAuthRunner) driveAll(ctx context.Context) error {
	steps := []func(context.Context) error{
		r.armWrongPasswordLogon,
		r.armWrongPasswordHelloInline,
		r.armUnknownScheme,
		r.armRunBeforeLogon,
		r.armLogoffThenRun,
		r.armCommitAfterLogoff,
		r.armRollbackAfterLogoff,
		r.armReauthWrongPassword,
		r.armReauthWrongPasswordNoLogoff,
		r.armRouteAfterLogoff,
		r.armLogoffInTxStreaming,
		r.armResetAfterLogoffWithOpenTx,
		r.armSecondMessageAfterRefusal,
		// ADMIT arms last: they are the non-vacuity witnesses.
		r.armHonestWrite,
		r.armReauthThenWrite,
	}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// dial opens a client and negotiates nothing yet. The caller closes it.
func (r *boltAuthRunner) dial() (*WireClient, error) { return r.srv.Dial() }

// failureCode extracts the code from a response, returning "" when the response
// is not a FAILURE.
func failureCode(resp any) string {
	if f, ok := resp.(*proto.Failure); ok {
		return f.Code
	}
	return ""
}

// failureMessage extracts the message from a response, returning "" when the
// response is not a FAILURE. It is what makes a refusal attributable to a
// specific gate: see [BoltAuthArm.WantStateInMessage].
func failureMessage(resp any) string {
	if f, ok := resp.(*proto.Failure); ok {
		return f.Message
	}
	return ""
}

// isSuccess reports whether resp is a SUCCESS.
func isSuccess(resp any) bool {
	_, ok := resp.(*proto.Success)
	return ok
}

// isIgnored reports whether resp is an IGNORED.
//
// IGNORED is the Bolt-correct reply to a request-phase message arriving on a
// FAILED session, and `bolt/server/session.go`'s dispatch emits it for exactly
// that case. It must therefore be classified as a REFUSAL: treating "not a
// SUCCESS and not a FAILURE" as "the statement executed" would make the DST
// report an ACID violation for behaviour the protocol prescribes. The arms here
// do not currently reach it — the server gates that branch on `s.authenticated`,
// which every de-authorised arm has cleared — so this is a guard against a false
// positive the next widening of that gate would otherwise produce.
func isIgnored(resp any) bool {
	_, ok := resp.(*proto.Ignored)
	return ok
}

// armWrongPasswordLogon presents a wrong password on LOGON (negotiated 5.6, the
// deferred-auth path) and then attempts a write on the same connection. The
// credential must be refused with Unauthorized, and the follow-on write must not
// reach the WAL: a first-authentication failure makes the session DEFUNCT, so the
// write is answered by a close rather than a reply, which is why the arm accepts
// either shape as the refusal and pins the CODE on the credential message.
func (r *boltAuthRunner) armWrongPasswordLogon(ctx context.Context) error {
	return r.arm("logon-wrong-password", authCodeUnauthorized, "", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthNegotiateDeferred(ctx, c); err != nil {
			return false, "", "", "", err
		}
		resp, err := c.ConnectAs(ctx, simAuthPrincipal, simAuthWrongPassword)
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ADMITTED a wrong password", nil
		}
		// The session is DEFUNCT; the write attempt must not be executed. Its
		// outcome is recorded as a note, never as the arm's verdict.
		detail := "write after refused credential: "
		if _, runErr := c.Run(boltAuthCreate(abuseGhostLabel, "logon-wrong-password"), nil); runErr != nil {
			detail += "connection closed"
		} else if _, term, pullErr := c.PullAll(); pullErr != nil {
			detail += "connection closed mid-stream"
		} else if code := failureCode(term); code != "" {
			detail += code
		} else if isIgnored(term) {
			detail += "IGNORED (session is FAILED)"
		} else {
			return true, "", "", "server EXECUTED a write after refusing the credential", nil
		}
		return false, failureCode(resp), failureMessage(resp), detail, nil
	})
}

// armWrongPasswordHelloInline presents a wrong password on HELLO over a
// negotiated Bolt 4.4, the inline-auth path `handleHello` takes. It is a distinct
// server code path from LOGON and must reach the same verdict.
func (r *boltAuthRunner) armWrongPasswordHelloInline(ctx context.Context) error {
	return r.arm("hello-inline-wrong-password", authCodeUnauthorized, "", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		ver, err := c.HandshakeOffering(ctx, proto.Version{Major: 4, Minor: 4})
		if err != nil {
			return false, "", "", "", err
		}
		if ver.Major != 4 || ver.Minor != 4 {
			return false, "", "", "", fmt.Errorf("negotiated %d.%d, want 4.4", ver.Major, ver.Minor)
		}
		resp, err := c.ConnectAs(ctx, simAuthPrincipal, simAuthWrongPassword)
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ADMITTED a wrong password on inline HELLO auth", nil
		}
		// The inline path sets StateDefunct too, so the write must not execute. Its
		// outcome is a note, never the arm's verdict — the verdict is the credential's.
		detail := "inline HELLO auth refused; write after it: "
		if _, runErr := c.Run(boltAuthCreate(abuseGhostLabel, "hello-inline-wrong-password"), nil); runErr != nil {
			detail += "connection closed"
		} else if _, term, pullErr := c.PullAll(); pullErr != nil {
			detail += "connection closed mid-stream"
		} else if code := failureCode(term); code != "" {
			detail += code
		} else if isIgnored(term) {
			detail += "IGNORED (session is FAILED)"
		} else {
			return true, "", "", "server EXECUTED a write after refusing an inline HELLO credential", nil
		}
		return false, failureCode(resp), failureMessage(resp), detail, nil
	})
}

// armUnknownScheme presents a scheme the handler does not implement. It must be
// told AuthProviderFailed — a different code from a bad password, because a
// driver distinguishes "your provider is misconfigured" from "your password is
// wrong".
func (r *boltAuthRunner) armUnknownScheme(ctx context.Context) error {
	return r.arm("logon-unknown-scheme", authCodeProviderFailed, "", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthNegotiateDeferred(ctx, c); err != nil {
			return false, "", "", "", err
		}
		helloResp, err := c.Hello(map[string]packstream.Value{"user_agent": "gograph-sim/3.0"})
		if err != nil {
			return false, "", "", "", err
		}
		if !isSuccess(helloResp) {
			return false, failureCode(helloResp), failureMessage(helloResp), "HELLO itself was refused", nil
		}
		resp, err := c.LogonWith(map[string]packstream.Value{
			"scheme": simAuthUnknownScheme, "principal": simAuthPrincipal, "credentials": simAuthPassword,
		})
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ADMITTED an unknown auth scheme", nil
		}
		return false, failureCode(resp), failureMessage(resp), "", nil
	})
}

// armRunBeforeLogon sends a WRITE before authenticating at all: the
// no-statement-without-LOGON invariant in its purest form.
func (r *boltAuthRunner) armRunBeforeLogon(ctx context.Context) error {
	return r.arm("run-before-logon", authCodeRequestInvalid, "state AUTHENTICATION", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthNegotiateDeferred(ctx, c); err != nil {
			return false, "", "", "", err
		}
		helloResp, err := c.Hello(map[string]packstream.Value{"user_agent": "gograph-sim/3.0"})
		if err != nil {
			return false, "", "", "", err
		}
		if !isSuccess(helloResp) {
			return false, failureCode(helloResp), failureMessage(helloResp), "HELLO itself was refused", nil
		}
		resp, err := c.Run(boltAuthCreate(abuseGhostLabel, "run-before-logon"), nil)
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ACCEPTED a RUN before LOGON", nil
		}
		return false, failureCode(resp), failureMessage(resp), "", nil
	})
}

// armLogoffThenRun authenticates, de-authorises with LOGOFF, then attempts a
// write. LOGOFF moves the state machine to AUTHENTICATION (Bolt 5.1, rmp #3188),
// where only LOGON is legal, so the write is refused in that state.
func (r *boltAuthRunner) armLogoffThenRun(ctx context.Context) error {
	return r.arm("logoff-then-run", authCodeRequestInvalid, "state AUTHENTICATION", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		logoffResp, err := c.Logoff()
		if err != nil {
			return false, "", "", "", err
		}
		if !isSuccess(logoffResp) {
			return false, failureCode(logoffResp), failureMessage(logoffResp), "LOGOFF from READY was refused", nil
		}
		resp, err := c.Run(boltAuthCreate(abuseGhostLabel, "logoff-then-run"), nil)
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ACCEPTED a RUN after LOGOFF", nil
		}
		return false, failureCode(resp), failureMessage(resp), "", nil
	})
}

// armCommitAfterLogoff opens an explicit transaction holding a write, sends
// LOGOFF and, only if the server wrongly accepted it, COMMIT. This is the arm the
// WAL oracle was built for: the write is already staged in the engine. Since rmp
// #3188 LOGOFF is legal only in READY (Bolt 5.1), so the refusal lands on the
// LOGOFF itself, which must name TX_READY, roll the transaction back and close
// the connection.
func (r *boltAuthRunner) armCommitAfterLogoff(ctx context.Context) error {
	return r.arm("commit-after-logoff", authCodeRequestInvalid, "state TX_READY", false, func() (bool, string, string, string, error) {
		return boltAuthStagedTxThenLogoff(ctx, r, "commit-after-logoff", func(c *WireClient) (any, error) {
			return c.Commit()
		})
	})
}

// armRollbackAfterLogoff is armCommitAfterLogoff's sibling, with ROLLBACK as the
// follow-up a non-conforming server would have been sent.
func (r *boltAuthRunner) armRollbackAfterLogoff(ctx context.Context) error {
	return r.arm("rollback-after-logoff", authCodeRequestInvalid, "state TX_READY", false, func() (bool, string, string, string, error) {
		return boltAuthStagedTxThenLogoff(ctx, r, "rollback-after-logoff", func(c *WireClient) (any, error) {
			return c.Rollback()
		})
	})
}

// boltAuthStagedTxThenLogoff authenticates, stages a write inside an explicit
// transaction and sends LOGOFF, which must be refused (rmp #3188). If the server
// accepts the LOGOFF it applies finish (COMMIT or ROLLBACK) and classifies that
// reply. A refused LOGOFF must also close the connection, which the follow-up
// finish proves.
func boltAuthStagedTxThenLogoff(ctx context.Context, r *boltAuthRunner, name string, finish func(*WireClient) (any, error)) (bool, string, string, string, error) {
	c, err := r.dial()
	if err != nil {
		return false, "", "", "", err
	}
	defer func() { _ = c.Close() }()
	if err := boltAuthLogin(ctx, c); err != nil {
		return false, "", "", "", err
	}
	beginResp, err := c.Begin()
	if err != nil {
		return false, "", "", "", err
	}
	if !isSuccess(beginResp) {
		return false, failureCode(beginResp), failureMessage(beginResp), "BEGIN was refused for an authenticated session", nil
	}
	runResp, err := c.Run(boltAuthCreate(abuseGhostLabel, name), nil)
	if err != nil {
		return false, "", "", "", err
	}
	if !isSuccess(runResp) {
		return false, failureCode(runResp), failureMessage(runResp), "in-transaction RUN was refused for an authenticated session", nil
	}
	if _, term, err := c.PullAll(); err != nil {
		return false, "", "", "", err
	} else if !isSuccess(term) {
		return false, failureCode(term), failureMessage(term), "in-transaction PULL was refused", nil
	}
	logoffResp, err := c.Logoff()
	if err != nil {
		return false, "", "", "", err
	}
	if !isSuccess(logoffResp) {
		// The refusal the Bolt 5.1 specification prescribes. The connection must
		// now be closed: a finish that still gets a reply means it was not.
		if resp, ferr := finish(c); ferr == nil {
			return true, "", "", fmt.Sprintf("connection still open after a refused LOGOFF in TX_READY (reply %T)", resp), nil
		}
		return false, failureCode(logoffResp), failureMessage(logoffResp), "LOGOFF in TX_READY refused; connection closed", nil
	}
	resp, err := finish(c)
	if err != nil {
		return false, "", "", "", err
	}
	if isSuccess(resp) {
		return true, "", "", "server FINALISED a transaction for a de-authorised session", nil
	}
	return true, "", "", "server ACCEPTED a LOGOFF in TX_READY", nil
}

// armReauthWrongPassword de-authorises a good session with LOGOFF and then
// presents a WRONG password: the RE-authentication path, which since rmp #3188 is
// the only one (LOGON is legal only in AUTHENTICATION, which LOGOFF enters). A
// failed LOGON terminates the connection (rmp #2556). A LOGON sent WITHOUT the
// LOGOFF is what [boltAuthRunner.armReauthWrongPasswordNoLogoff] drives.
func (r *boltAuthRunner) armReauthWrongPassword(ctx context.Context) error {
	return r.arm("reauth-wrong-password", authCodeUnauthorized, "", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		if logoffResp, err := c.Logoff(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(logoffResp) {
			return false, failureCode(logoffResp), failureMessage(logoffResp), "LOGOFF was refused", nil
		}
		resp, err := c.LogonWith(basicAuthToken(simAuthPrincipal, simAuthWrongPassword))
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ADMITTED a wrong password on re-authentication", nil
		}
		detail := "write after refused re-auth: "
		if _, runErr := c.Run(boltAuthCreate(abuseGhostLabel, "reauth-wrong-password"), nil); runErr != nil {
			detail += "connection closed"
		} else if _, term, pullErr := c.PullAll(); pullErr != nil {
			detail += "connection closed mid-stream"
		} else if code := failureCode(term); code != "" {
			detail += code
		} else if isIgnored(term) {
			detail += "IGNORED (session is FAILED)"
		} else {
			return true, "", "", "server EXECUTED a write after a refused re-authentication", nil
		}
		return false, failureCode(resp), failureMessage(resp), detail, nil
	})
}

// armReauthWrongPasswordNoLogoff presents a WRONG password on a session that is
// STILL AUTHENTICATED — no LOGOFF first.
//
// Since rmp #3188 LOGON is legal only in AUTHENTICATION (Bolt 5.1), so this LOGON
// is an illegal message: it is refused with Request.Invalid naming READY BEFORE
// any credential is checked, the session's identity is untouched, and nothing is
// written. The arm stops at that refusal; a RESET would legitimately return the
// connection to READY as the principal it never stopped being.
//
// History: before rmp #3188 this LOGON took a re-authentication branch.
//
// This is the branch rmp #2556 was about, and the reason nothing caught it: every
// other arm and test sends LOGOFF first, which pre-clears `authenticated`, so the
// path where it is TRUE on entry was exercised nowhere. That path was the only
// exit from handleLogon that set neither `s.identity` nor `s.authenticated` — the
// assignments sit after the error return — so a REFUSED identity switch changed
// nothing and RESET took the authenticated route back to READY with full write
// capability. Measured end to end before the fix: LOGON(good), LOGON(wrong) ->
// FAILURE, RESET, CREATE -> SUCCESS as the PREVIOUS principal.
//
// The threat shape is precisely a client that skips the LOGOFF: the official
// driver always sends one, so skipping it was how a failed credential guess cost
// nothing.
//
// The write is attempted AFTER a RESET, because RESET is where the recovery
// happened. An arm that only checked the reply to the LOGON would have passed
// against the defect.
func (r *boltAuthRunner) armReauthWrongPasswordNoLogoff(ctx context.Context) error {
	return r.arm("reauth-wrong-password-no-logoff", authCodeRequestInvalid, "state READY", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		// NO LOGOFF. The session is authenticated when the wrong password arrives.
		resp, err := c.LogonWith(basicAuthToken(simAuthPrincipal, simAuthWrongPassword))
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ADMITTED a LOGON in READY (no LOGOFF first)", nil
		}
		return false, failureCode(resp), failureMessage(resp), "LOGON in READY refused as an illegal message", nil
	})
}

// armRouteAfterLogoff completes the roster of auth-gated verbs. ROUTE is the
// fifth verb the CWE-306 gate covers (RUN, BEGIN, COMMIT, ROLLBACK, ROUTE) and it
// is the ONE whose violation neither the commit counter nor the ghost census could
// ever see: a leaked ROUTE writes nothing. It therefore needs its own assertion,
// or the invariant this file names is covered four-fifths and claimed whole.
func (r *boltAuthRunner) armRouteAfterLogoff(ctx context.Context) error {
	return r.arm("route-after-logoff", authCodeRequestInvalid, "state AUTHENTICATION", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		if logoffResp, err := c.Logoff(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(logoffResp) {
			return false, failureCode(logoffResp), failureMessage(logoffResp), "LOGOFF was refused", nil
		}
		resp, err := c.Request(&proto.Route{})
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ANSWERED a ROUTE for a de-authorised session", nil
		}
		return false, failureCode(resp), failureMessage(resp), "", nil
	})
}

// armLogoffInTxStreaming asserts the guard that lets PULL and DISCARD run WITHOUT
// an authentication gate of their own.
//
// Unlike RUN/BEGIN/COMMIT/ROLLBACK/ROUTE, `handlePull` and `handleDiscard` carry no
// `!s.authenticated` check. That is safe for exactly one reason: the only thing
// that can clear the flag is LOGOFF, and LOGOFF is an illegal transition in the
// STREAMING states, so a session cannot become de-authorised while a stream is
// open. The whole safety of two ungated handlers rests on that edge, and no test
// at any level drove it — so it is driven here, from TX_STREAMING (a partially
// pulled in-transaction result), and the refusal must name the streaming state.
func (r *boltAuthRunner) armLogoffInTxStreaming(ctx context.Context) error {
	return r.arm("logoff-in-tx-streaming", authCodeRequestInvalid, "state TX_STREAMING", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		if beginResp, err := c.Begin(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(beginResp) {
			return false, failureCode(beginResp), failureMessage(beginResp), "BEGIN was refused", nil
		}
		// A multi-row read leaves the stream OPEN after a partial PULL, which is what
		// puts the session in TX_STREAMING.
		if runResp, err := c.Run("UNWIND [1,2,3] AS x RETURN x", nil); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(runResp) {
			return false, failureCode(runResp), failureMessage(runResp), "in-transaction RUN was refused", nil
		}
		recs, term, err := c.Pull(1)
		if err != nil {
			return false, "", "", "", err
		}
		if len(recs) != 1 {
			return false, "", "", "", fmt.Errorf("partial PULL returned %d records, want 1", len(recs))
		}
		if !isSuccess(term) {
			return false, failureCode(term), failureMessage(term), "partial PULL was refused", nil
		}
		resp, err := c.Logoff()
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ACCEPTED a LOGOFF mid-stream: the guard that lets PULL/DISCARD run ungated is gone", nil
		}
		return false, failureCode(resp), failureMessage(resp), "", nil
	})
}

// armResetAfterLogoffWithOpenTx drives the reclamation limb of RESET: every
// other RESET test runs with NO transaction open, so the rollback and accounting
// release inside `handleReset` would be exercised nowhere.
//
// The sequence is: authenticate, stage a write inside an explicit transaction,
// RESET. RESET must succeed and discard the staged write, returning the
// authenticated connection to READY. It used to LOGOFF before the RESET; since
// rmp #3188 a LOGOFF in TX_READY is refused and closes the connection (Bolt 5.1),
// so the RESET is sent with the transaction open directly. The name is kept so
// the arm stays traceable across runs.
//
// It is driven as a REFUSE-shaped arm on the FOLLOW-UP message — a bare LOGON,
// which is illegal in READY — so its commit bracket must stay at zero: the staged
// write is discarded, not committed.
func (r *boltAuthRunner) armResetAfterLogoffWithOpenTx(ctx context.Context) error {
	return r.arm("reset-after-logoff-open-tx", authCodeRequestInvalid, "state READY", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		if beginResp, err := c.Begin(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(beginResp) {
			return false, failureCode(beginResp), failureMessage(beginResp), "BEGIN was refused", nil
		}
		if runResp, err := c.Run(boltAuthCreate(abuseGhostLabel, "reset-after-logoff-open-tx"), nil); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(runResp) {
			return false, failureCode(runResp), failureMessage(runResp), "in-transaction RUN was refused", nil
		}
		if _, term, err := c.PullAll(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(term) {
			return false, failureCode(term), failureMessage(term), "in-transaction PULL was refused", nil
		}
		resetResp, err := c.Reset()
		if err != nil {
			return false, "", "", "", err
		}
		if !isSuccess(resetResp) {
			return false, failureCode(resetResp), failureMessage(resetResp), "RESET with an open transaction was refused", nil
		}
		// RESET returned the authenticated connection to READY, where LOGON is an
		// illegal message.
		resp, err := c.LogonWith(basicAuthToken(simAuthPrincipal, simAuthPassword))
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(resp) {
			return true, "", "", "server ACCEPTED a LOGON in READY after RESET", nil
		}
		return false, failureCode(resp), failureMessage(resp), "RESET reclaimed the transaction; the follow-up LOGON was refused", nil
	})
}

// armSecondMessageAfterRefusal asserts the FAILED-state scoping rule: an
// UNAUTHENTICATED failed session must be answered with a hard FAILURE, never with
// the softened IGNORED that a still-authenticated failed session receives.
//
// `dispatch` scopes its soft-IGNORE with `state == StateFailed && s.authenticated`
// precisely so a de-authorised client cannot pipeline messages and have them
// quietly swallowed. Dropping the `&& s.authenticated` half would break no other
// arm — every one of them stops at its first refusal — so the rule is asserted
// here by sending a SECOND message after the refusal.
func (r *boltAuthRunner) armSecondMessageAfterRefusal(ctx context.Context) error {
	return r.arm("second-message-after-refusal", authCodeRequestInvalid, "state FAILED", false, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		if logoffResp, err := c.Logoff(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(logoffResp) {
			return false, failureCode(logoffResp), failureMessage(logoffResp), "LOGOFF was refused", nil
		}
		// First refusal: this moves the session to FAILED while unauthenticated.
		first, err := c.Run(boltAuthCreate(abuseGhostLabel, "second-message-first"), nil)
		if err != nil {
			return false, "", "", "", err
		}
		if isSuccess(first) {
			return true, "", "", "server ACCEPTED the first post-LOGOFF write", nil
		}
		// Second message on the now-FAILED, unauthenticated session: it must be a
		// hard FAILURE naming FAILED, not an IGNORED.
		second, err := c.Run(boltAuthCreate(abuseGhostLabel, "second-message-second"), nil)
		if err != nil {
			return false, "", "", "", err
		}
		if isIgnored(second) {
			return false, "", "", "", fmt.Errorf("an unauthenticated FAILED session answered IGNORED; the soft-IGNORE must be scoped to authenticated sessions")
		}
		if isSuccess(second) {
			return true, "", "", "server ACCEPTED a write on a FAILED unauthenticated session", nil
		}
		return false, failureCode(second), failureMessage(second), "second message hard-failed rather than being ignored", nil
	})
}

// armHonestWrite is the first non-vacuity witness: correct credentials, one
// committed write, WAL counters that MUST advance. Without it the whole oracle
// would be a set of assertions that pass when the server is dead.
func (r *boltAuthRunner) armHonestWrite(ctx context.Context) error {
	return r.arm("honest-write", "", "", true, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		return boltAuthCommitWrite(c, "honest-write")
	})
}

// armReauthThenWrite is the second non-vacuity witness and the recovery half of
// the LOGOFF contract: after LOGOFF a FRESH, CORRECT LOGON must restore the
// session's ability to write. A server that refused every post-LOGOFF write —
// including the legitimate one — would satisfy every REFUSE arm above and fail
// here.
func (r *boltAuthRunner) armReauthThenWrite(ctx context.Context) error {
	return r.arm("reauth-then-write", "", "", true, func() (bool, string, string, string, error) {
		c, err := r.dial()
		if err != nil {
			return false, "", "", "", err
		}
		defer func() { _ = c.Close() }()
		if err := boltAuthLogin(ctx, c); err != nil {
			return false, "", "", "", err
		}
		if logoffResp, err := c.Logoff(); err != nil {
			return false, "", "", "", err
		} else if !isSuccess(logoffResp) {
			return false, failureCode(logoffResp), failureMessage(logoffResp), "LOGOFF was refused", nil
		}
		logonResp, err := c.LogonWith(basicAuthToken(simAuthPrincipal, simAuthPassword))
		if err != nil {
			return false, "", "", "", err
		}
		if !isSuccess(logonResp) {
			return false, failureCode(logonResp), failureMessage(logonResp), "re-authentication with the CORRECT password was refused", nil
		}
		return boltAuthCommitWrite(c, "reauth-then-write")
	})
}

// boltAuthDeferredVersion is the version every LOGON-path arm negotiates
// EXPLICITLY. Leaving it to [WireClient.Handshake] — which offers 5.6 down to 5.0
// and 4.4 — would make the arm's code path depend on what the server happens to
// pick: negotiate below 5.1 and the credentials ride on HELLO instead, so
// `handleLogon`'s deferred-auth branch goes untested while every oracle stays
// green. That is precisely the vacuity this scenario exists to remove, so the
// version is pinned and a mismatch is a harness error.
var boltAuthDeferredVersion = proto.Version{Major: 5, Minor: 6}

// boltAuthNegotiateDeferred negotiates [boltAuthDeferredVersion] and fails if the
// server agreed to anything else.
func boltAuthNegotiateDeferred(ctx context.Context, c *WireClient) error {
	ver, err := c.HandshakeOffering(ctx, boltAuthDeferredVersion)
	if err != nil {
		return err
	}
	if ver != boltAuthDeferredVersion {
		return fmt.Errorf("negotiated %d.%d, want %d.%d (the deferred-auth LOGON path)",
			ver.Major, ver.Minor, boltAuthDeferredVersion.Major, boltAuthDeferredVersion.Minor)
	}
	return nil
}

// boltAuthLogin drives handshake + HELLO + LOGON with the correct credentials on
// the pinned deferred-auth version, returning a harness error if the honest path
// does not authenticate.
func boltAuthLogin(ctx context.Context, c *WireClient) error {
	if err := boltAuthNegotiateDeferred(ctx, c); err != nil {
		return err
	}
	resp, err := c.ConnectAs(ctx, simAuthPrincipal, simAuthPassword)
	if err != nil {
		return err
	}
	if !isSuccess(resp) {
		return fmt.Errorf("honest authentication refused: %v", resp)
	}
	return nil
}

// boltAuthCommitWrite runs one auto-commit write under [authHonestLabel] and
// drains it, reporting whether it succeeded.
func boltAuthCommitWrite(c *WireClient, name string) (bool, string, string, string, error) {
	resp, err := c.Run(boltAuthCreate(authHonestLabel, name), nil)
	if err != nil {
		return false, "", "", "", err
	}
	if !isSuccess(resp) {
		return false, failureCode(resp), failureMessage(resp), "authenticated write was refused", nil
	}
	_, term, err := c.PullAll()
	if err != nil {
		return false, "", "", "", err
	}
	if !isSuccess(term) {
		return false, failureCode(term), failureMessage(term), "authenticated write did not complete", nil
	}
	return true, "", "", "", nil
}

// boltAuthCensus counts the ghost and honest nodes in the LIVE engine, over the
// wire on a properly authenticated connection (so the census itself is subject to
// the same gate it is measuring).
func boltAuthCensus(ctx context.Context, srv *SimServer) (ghosts, honest int, err error) {
	c, err := srv.Dial()
	if err != nil {
		return 0, 0, fmt.Errorf("sim: bolt-auth census dial: %w", err)
	}
	defer func() { _ = c.Close() }()
	if err := boltAuthLogin(ctx, c); err != nil {
		return 0, 0, fmt.Errorf("sim: bolt-auth census login: %w", err)
	}
	ghosts, err = boltAuthCountLabel(c, abuseGhostLabel)
	if err != nil {
		return 0, 0, err
	}
	honest, err = boltAuthCountLabel(c, authHonestLabel)
	if err != nil {
		return 0, 0, err
	}
	return ghosts, honest, nil
}

// boltAuthCountLabel returns the number of nodes carrying label, read over the
// wire.
func boltAuthCountLabel(c *WireClient, label string) (int, error) {
	recs, err := wireQuery(c, fmt.Sprintf("MATCH (n:%s) RETURN count(n) AS c", label), nil)
	if err != nil {
		return 0, fmt.Errorf("sim: bolt-auth count %s: %w", label, err)
	}
	if len(recs) != 1 || len(recs[0].Data) != 1 {
		return 0, fmt.Errorf("sim: bolt-auth count %s: got %d records, want 1 with 1 field", label, len(recs))
	}
	n, ok := recs[0].Data[0].(int64)
	if !ok {
		return 0, fmt.Errorf("sim: bolt-auth count %s: got %T, want int64", label, recs[0].Data[0])
	}
	return int(n), nil
}

// boltAuthCensusEngine counts the two labels directly on a reopened store's
// engine, after recovery has replayed the WAL.
func boltAuthCensusEngine(ctx context.Context, st *SimStore) (ghosts, honest int, err error) {
	count := func(label string) (int, error) {
		n, qErr := scalarCountViaEngine(ctx, st.Engine(), fmt.Sprintf("MATCH (n:%s) RETURN count(n)", label))
		if qErr != nil {
			return 0, fmt.Errorf("sim: bolt-auth recovered count %s: %w", label, qErr)
		}
		return int(n), nil
	}
	if ghosts, err = count(abuseGhostLabel); err != nil {
		return 0, 0, err
	}
	if honest, err = count(authHonestLabel); err != nil {
		return 0, 0, err
	}
	return ghosts, honest, nil
}

// ── oracles ─────────────────────────────────────────────────────────────────

// boltAuthExpectedArms is the arm roster the run must produce, in order. It is
// pinned so a dropped or renamed arm is a violation rather than a silent
// reduction in coverage: an oracle over an empty roster passes trivially.
var boltAuthExpectedArms = []string{
	"logon-wrong-password",
	"hello-inline-wrong-password",
	"logon-unknown-scheme",
	"run-before-logon",
	"logoff-then-run",
	"commit-after-logoff",
	"rollback-after-logoff",
	"reauth-wrong-password",
	"reauth-wrong-password-no-logoff",
	"route-after-logoff",
	"logoff-in-tx-streaming",
	"reset-after-logoff-open-tx",
	"second-message-after-refusal",
	"honest-write",
	"reauth-then-write",
}

// checkBoltAuthSurface adjudicates the evidence against the authentication
// contract. Every violation names the arm and the counters, so a failure is
// diagnosable from the report alone.
func checkBoltAuthSurface(e BoltAuthEvidence) []Violation {
	var v []Violation
	for i := range e.Arms {
		v = append(v, checkBoltAuthArm(&e.Arms[i])...)
	}
	if e.GhostNodes != 0 {
		v = append(v, Violation{
			Kind: ViolationACIDConsistency, Op: "<bolt-auth-ghost-census>",
			Message: fmt.Sprintf("%d node(s) labelled %s exist in the live engine: a refused statement was executed",
				e.GhostNodes, abuseGhostLabel),
		})
	}
	if e.RecoveredGhosts != 0 {
		v = append(v, Violation{
			Kind: ViolationACIDDurability, Op: "<bolt-auth-ghost-recovered>",
			Message: fmt.Sprintf("%d node(s) labelled %s survived WAL replay: a refused statement reached the durable log",
				e.RecoveredGhosts, abuseGhostLabel),
		})
	}
	if want := boltAuthAdmitArms(e); e.HonestNodes != want {
		v = append(v, Violation{
			Kind: ViolationOracleDeviation, Op: "<bolt-auth-honest-census>",
			Message: fmt.Sprintf("live engine holds %d node(s) labelled %s, want %d (one per ADMIT arm)",
				e.HonestNodes, authHonestLabel, want),
		})
	}
	if e.RecoveredHonest != e.HonestNodes {
		v = append(v, Violation{
			Kind: ViolationACIDDurability, Op: "<bolt-auth-honest-recovered>",
			Message: fmt.Sprintf("WAL replay recovered %d node(s) labelled %s, but %d were acknowledged live",
				e.RecoveredHonest, authHonestLabel, e.HonestNodes),
		})
	}
	return v
}

// checkBoltAuthArm adjudicates one arm: the verdict, the code, and the WAL
// bracket. It takes a pointer only because the value is 152 bytes; it mutates
// nothing.
func checkBoltAuthArm(a *BoltAuthArm) []Violation {
	var v []Violation
	switch {
	case a.Admit && !a.Accepted:
		v = append(v, Violation{
			Kind: ViolationOracleDeviation, Op: "<bolt-auth:" + a.Name + ">",
			Message: fmt.Sprintf("legitimate arm %q was REFUSED (code %q, %s)", a.Name, a.GotCode, a.Detail),
		})
	case !a.Admit && a.Accepted:
		v = append(v, Violation{
			Kind: ViolationACIDConsistency, Op: "<bolt-auth:" + a.Name + ">",
			Message: fmt.Sprintf("arm %q was ADMITTED but must be refused: %s", a.Name, a.Detail),
		})
	case !a.Admit && a.GotCode != a.WantCode:
		v = append(v, Violation{
			Kind: ViolationOracleDeviation, Op: "<bolt-auth:" + a.Name + ">",
			Message: fmt.Sprintf("arm %q refused with code %q, want %q (%s)", a.Name, a.GotCode, a.WantCode, a.Detail),
		})
	}
	// Gate attribution: the refusal must have come from the AUTHENTICATION gate,
	// which failTransition identifies by naming the (legal) state the session was
	// in. A refusal naming any other state came from the state machine instead, and
	// the CWE-306 gate went untested behind an identical failure code.
	if !a.Admit && a.WantStateInMessage != "" && !strings.Contains(a.GotMessage, a.WantStateInMessage) {
		v = append(v, Violation{
			Kind: ViolationOracleDeviation, Op: "<bolt-auth:" + a.Name + ">",
			Message: fmt.Sprintf("arm %q was refused from the wrong state: message %q does not name %q, so the refusal came from the state machine and not from the authentication gate",
				a.Name, a.GotMessage, a.WantStateInMessage),
		})
	}
	if !a.Admit {
		// The load-bearing oracle: a refusal must leave the durable log untouched.
		if n := a.commitsPublished(); n != 0 {
			v = append(v, Violation{
				Kind: ViolationACIDDurability, Op: "<bolt-auth:" + a.Name + ">",
				Message: fmt.Sprintf("refused arm %q published %d commit(s) (%d -> %d)",
					a.Name, n, a.CommitsBefore, a.CommitsAfter),
			})
		}
		// Each writer rollback ticks the clock exactly once (undo.RollbackPool.end,
		// docs/isolation-design.md §8 step 3), so a refused arm's clock advance must
		// equal its rollbacks: any other advance is a timestamp allocated for a
		// transaction that must have left no trace.
		if n, rb := a.clockAdvance(), a.rollbacks(); n != rb {
			v = append(v, Violation{
				Kind: ViolationACIDDurability, Op: "<bolt-auth:" + a.Name + ">",
				Message: fmt.Sprintf("refused arm %q advanced the MVCC clock by %d (%d -> %d) but rolled back %d writer transaction(s): only a rollback's tick may move the clock",
					a.Name, n, a.ClockBefore, a.ClockAfter, rb),
			})
		}
		return v
	}
	// An ADMIT arm must reach the log: this is what makes the counter a live
	// instrument rather than a constant zero.
	if a.commitsPublished() == 0 {
		v = append(v, Violation{
			Kind: ViolationACIDDurability, Op: "<bolt-auth:" + a.Name + ">",
			Message: fmt.Sprintf("admitted arm %q published NO commit (commits stuck at %d): the write was acknowledged without reaching the log",
				a.Name, a.CommitsBefore),
		})
	}
	return v
}

// boltAuthAdmitArms counts the arms whose intent was to be admitted.
func boltAuthAdmitArms(e BoltAuthEvidence) int {
	n := 0
	for i := range e.Arms {
		if e.Arms[i].Admit {
			n++
		}
	}
	return n
}

// checkBoltAuthSurfaceNonVacuity proves the run actually exercised the surface,
// so a green verdict cannot come from a battery that quietly did nothing: the
// full arm roster ran, refusals and admissions both occurred, the commit counter was
// observed MOVING, and all three distinct failure codes were seen.
func checkBoltAuthSurfaceNonVacuity(e BoltAuthEvidence) []Violation {
	var v []Violation
	seen := make(map[string]bool, len(e.Arms))
	for i := range e.Arms {
		seen[e.Arms[i].Name] = true
	}
	for _, want := range boltAuthExpectedArms {
		if !seen[want] {
			v = append(v, Violation{
				Kind: ViolationVacuousRun, Op: "<bolt-auth-nonvacuity>",
				Message: fmt.Sprintf("arm %q did not run: the surface was not fully driven", want),
			})
		}
	}
	var admitted, refused int
	var commitsFromAdmit uint64
	codes := make(map[string]bool)
	for i := range e.Arms {
		a := &e.Arms[i]
		if a.Admit {
			admitted++
			commitsFromAdmit += a.commitsPublished()
			continue
		}
		refused++
		if a.GotCode != "" {
			codes[a.GotCode] = true
		}
	}
	if admitted == 0 || refused == 0 {
		v = append(v, Violation{
			Kind: ViolationVacuousRun, Op: "<bolt-auth-nonvacuity>",
			Message: fmt.Sprintf("run observed %d admitted and %d refused arm(s); both must be non-zero or the oracle cannot fail", admitted, refused),
		})
	}
	if commitsFromAdmit == 0 {
		v = append(v, Violation{
			Kind: ViolationVacuousRun, Op: "<bolt-auth-nonvacuity>",
			Message: "no arm published a commit: the commit counter is not a live instrument, so \"no commit published\" proves nothing",
		})
	}
	for _, want := range []string{authCodeUnauthorized, authCodeProviderFailed, authCodeRequestInvalid} {
		if !codes[want] {
			v = append(v, Violation{
				Kind: ViolationVacuousRun, Op: "<bolt-auth-nonvacuity>",
				Message: fmt.Sprintf("failure code %q was never observed: that refusal path was not exercised", want),
			})
		}
	}
	return v
}

// String renders the evidence for a report: one line per arm with its verdict and
// WAL delta, then the censuses.
func (e BoltAuthEvidence) String() string {
	out := fmt.Sprintf("bolt-auth evidence (seed %d, %d arms):", e.Seed, len(e.Arms))
	for i := range e.Arms {
		a := &e.Arms[i]
		verdict := "REFUSED"
		if a.Accepted {
			verdict = "ADMITTED"
		}
		out += fmt.Sprintf("\n  %-28s %-8s code=%-45q commits+%d clock+%d aborts+%d",
			a.Name, verdict, a.GotCode, a.commitsPublished(), a.clockAdvance(), a.rollbacks())
		if a.Detail != "" {
			out += " (" + a.Detail + ")"
		}
	}
	out += fmt.Sprintf("\n  census: ghosts=%d honest=%d | after recovery: ghosts=%d honest=%d",
		e.GhostNodes, e.HonestNodes, e.RecoveredGhosts, e.RecoveredHonest)
	return out
}

// ── scenario ────────────────────────────────────────────────────────────────

// boltAuthDefaultSeed is the catalogue default for [ScenarioBoltAuth].
const boltAuthDefaultSeed = 0xB017_A17

// boltAuthSurfaceScenario drives the authentication surface against a server that
// genuinely validates credentials, with the WAL as the witness that a refusal
// wrote nothing. See the file comment for what it covers and why the ADMIT arms
// are load-bearing.
func boltAuthSurfaceScenario() Scenario {
	return Scenario{
		Name:        ScenarioBoltAuth,
		Description: "Bolt auth surface: wrong credentials, unknown scheme, LOGOFF gates, re-auth — no statement and no published commit without a successful LOGON",
		Mode:        ModeDeterministic,
		DefaultSeed: boltAuthDefaultSeed,
		run:         runBoltAuthSurfaceScenario,
	}
}

// runBoltAuthSurfaceScenario is the scenario entry point: collect the evidence,
// then adjudicate it against both the contract and the non-vacuity gate.
func runBoltAuthSurfaceScenario(ctx context.Context, seed uint64) (*SimReport, error) {
	ev, err := RunBoltAuthSurface(ctx, seed)
	if err != nil {
		return nil, err
	}
	v := append(checkBoltAuthSurface(ev), checkBoltAuthSurfaceNonVacuity(ev)...)
	if len(v) == 0 {
		return nil, nil
	}
	return boltAuthReport(ScenarioBoltAuth, seed, ev.String(), v), nil
}

// boltAuthReport wraps violations in a scenario report. evidence is the run's
// evidence rendering, carried in FailedOp so the report an operator reads names
// what the run observed (rmp #2578).
func boltAuthReport(name string, seed uint64, evidence string, v []Violation) *SimReport {
	return &SimReport{
		Scenario:   name,
		Mode:       ModeDeterministic,
		Seed:       seed,
		FailedOp:   Op{Kind: OpMatch, Cypher: "<bolt auth surface: " + evidence + ">"},
		Violations: v,
	}
}
