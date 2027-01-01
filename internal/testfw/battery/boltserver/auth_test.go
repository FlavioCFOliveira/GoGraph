package boltserver

// Authentication: success and failure at every Bolt version, custom handler
// errors and panics failing closed, and failure messages that disclose
// nothing of the handler's error.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// handlerDetail is a fragment of a handler error that must never reach a
// client.
const handlerDetail = "hunter2-ldap-cn=admin"

// customAuth is an AuthHandler with one behaviour per principal.
type customAuth struct{}

func (customAuth) Authenticate(scheme, user, pass string) (server.Identity, error) {
	switch user {
	case "boom":
		panic("auth backend exploded: " + handlerDetail)
	case "leak":
		return server.Identity{}, fmt.Errorf("ldap bind %s failed: connection refused", handlerDetail)
	case "both":
		// An identity AND an error: the error must win.
		return server.Identity{Principal: "both"}, errors.New("backend error " + handlerDetail)
	}
	return server.BasicAuthHandler{Validate: server.ConstantTimeValidate(principal, credentials)}.Authenticate(scheme, user, pass)
}

// authCase is one authentication attempt and its documented outcome.
type authCase struct {
	name string
	auth map[string]packstream.Value
	// code is the FAILURE code; "" means success.
	code string
	// message is the exact FAILURE message; "" with a code means any message
	// free of handlerDetail that starts with the generic internal-error text.
	message string
	// panics marks a handler panic: FAILURE or a closed connection.
	panics bool
}

// authVersions draws one inline-auth version (HELLO carries the credentials)
// and one deferred-auth version (LOGON carries them).
func authVersions(env *testfw.Env) []proto.Version {
	inline := testfw.Pick(env.Rand(), []proto.Version{{Major: 4, Minor: 4}, {Major: 5, Minor: 0}})
	deferred := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d,%d.%d", inline.Major, inline.Minor, deferred.Major, deferred.Minor))
	return []proto.Version{inline, deferred}
}

// TestAuthentication authenticates with BasicAuthHandler and with a custom
// handler at an inline-auth and a deferred-auth version. A refused attempt
// answers FAILURE and closes the connection (docs/bolt.md, LOGON; bolt/
// message.adoc HELLO), a RUN pipelined behind it never executes, and the
// FAILURE message is "Authentication failed." for ErrAuthFailed and
// ErrSchemeUnknown and the generic internal-error text for any other handler
// error (docs/bolt.md, Failure messages).
func TestAuthentication(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	basic := startServer(t, f.eng, &server.Options{})
	custom := startServer(t, f.eng, &server.Options{Auth: customAuth{}})
	noCreds := map[string]packstream.Value{"scheme": "basic", "principal": principal}
	servers := []struct {
		name  string
		srv   *boltServer
		cases []authCase
	}{
		{"BasicAuthHandler", basic, []authCase{
			{name: "valid", auth: authMap(principal, credentials)},
			{name: "wrong password", auth: authMap(principal, "wrong"), code: codeUnauthorized, message: authFailedMessage},
			{name: "wrong principal", auth: authMap("mallory", credentials), code: codeUnauthorized, message: authFailedMessage},
			{name: "empty credentials", auth: authMap(principal, ""), code: codeUnauthorized, message: authFailedMessage},
			{name: "no credentials", auth: noCreds, code: codeUnauthorized, message: authFailedMessage},
			{name: "unknown scheme", auth: map[string]packstream.Value{"scheme": "kerberos", "principal": principal, "credentials": credentials}, code: codeAuthProvider, message: authFailedMessage},
		}},
		{"custom", custom, []authCase{
			{name: "valid", auth: authMap(principal, credentials)},
			{name: "handler error", auth: authMap("leak", "x"), code: codeUnauthorized},
			{name: "identity and error", auth: authMap("both", "x"), code: codeUnauthorized},
			{name: "handler panic", auth: authMap("boom", "x"), panics: true},
		}},
	}
	attempt := 0
	for _, ver := range authVersions(env) {
		for _, s := range servers {
			for _, tc := range s.cases {
				attempt++
				label := fmt.Sprintf("AuthLeak%d", attempt) // one per attempt, so a leak fails only its own row
				t.Run(fmt.Sprintf("%d.%d/%s/%s", ver.Major, ver.Minor, s.name, tc.name), func(t *testing.T) {
					checkAuthCase(t, s.srv, ver, tc, label)
					if n := f.mustCount(ctx, t, label); n != 0 {
						t.Fatalf("%d :%s nodes: a RUN pipelined behind a refused authentication executed", n, label)
					}
					// A refusal, a panic included, harms no other session.
					login(t, s.srv.addr, ver).alive("a fresh session after the attempt")
				})
			}
		}
	}
}

// checkAuthCase plays one attempt with a writing RUN pipelined behind the
// message that carries the credentials.
func checkAuthCase(t *testing.T, srv *boltServer, ver proto.Version, tc authCase, label string) {
	t.Helper()
	c := dial(t, srv.addr, ver, nil)
	carrier := any(helloFor(ver, tc.auth))
	if versionAtLeast(ver, v51) {
		c.expect("HELLO", helloFor(ver, nil), kSuccess)
		carrier = &proto.Logon{Auth: tc.auth}
	}
	if err := c.send(carrier); err != nil {
		t.Fatal(err)
	}
	if tc.code == "" && !tc.panics {
		if rep, err := c.recv(); err != nil || rep.kind != kSuccess {
			t.Fatalf("authentication: %s (%v), want SUCCESS", rep, err)
		}
		c.alive("the authenticated session")
		return
	}
	if err := c.send(runMsg("CREATE (:"+label+")", nil)); err != nil {
		t.Fatal(err)
	}
	rep, err := c.recv()
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case tc.panics:
		if rep.kind != kFailure && rep.kind != kClosed {
			t.Fatalf("a panicking handler: %s, want FAILURE or a closed connection", rep)
		}
	case rep.kind != kFailure || rep.code != tc.code:
		t.Fatalf("authentication: %s, want FAILURE %s", rep, tc.code)
	case tc.message != "" && rep.message != tc.message:
		t.Fatalf("FAILURE message %q, want %q", rep.message, tc.message)
	case tc.message == "" && !strings.HasPrefix(rep.message, "An internal error occurred."):
		t.Fatalf("FAILURE message %q, want the generic internal-error text", rep.message)
	}
	if strings.Contains(rep.message, handlerDetail) || strings.Contains(rep.message, "ldap") {
		t.Fatalf("FAILURE message %q discloses the handler's error", rep.message)
	}
	c.mustClose("refused authentication", ioTimeout)
}

// TestReauthenticationFailsClosed logs off and logs on again: valid
// credentials re-authenticate (docs/bolt.md: re-authentication is LOGOFF then
// LOGON), wrong ones answer FAILURE and close the connection (docs/bolt.md,
// LOGON: "A failed authentication answers FAILURE and closes the
// connection").
func TestReauthenticationFailsClosed(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	srv := startServer(t, f.eng, &server.Options{})
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	c := login(t, srv.addr, ver)
	for range testfw.IntBetween(env.Rand(), 1, 3) {
		c.expect("LOGOFF", &proto.Logoff{}, kSuccess)
		c.expectFailure("RUN while logged off", runMsg("RETURN 1", nil), codeInvalid)
		c.mustClose("RUN while logged off", ioTimeout)
		c = login(t, srv.addr, ver)
		c.expect("LOGOFF", &proto.Logoff{}, kSuccess)
		c.expect("LOGON", &proto.Logon{Auth: authMap(principal, credentials)}, kSuccess)
		c.alive("the re-authenticated session")
	}
	c.expect("LOGOFF", &proto.Logoff{}, kSuccess)
	rep := c.expectFailure("LOGON with a wrong password", &proto.Logon{Auth: authMap(principal, "wrong")}, codeUnauthorized)
	if rep.message != authFailedMessage {
		t.Fatalf("FAILURE message %q, want %q", rep.message, authFailedMessage)
	}
	c.mustClose("failed re-authentication", ioTimeout)
}

// TestNoAuthHandlerRefused: a server without an AuthHandler is refused at
// construction (docs/bolt.md, Quick start: secure by default).
func TestNoAuthHandlerRefused(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	if _, err := server.NewServer(f.eng, server.Options{}); !errors.Is(err, server.ErrNoAuthHandler) {
		t.Fatalf("NewServer with a nil Auth: %v, want ErrNoAuthHandler", err)
	}
	// The explicit opt-out is accepted; it is the only way to run without
	// authentication.
	srv := startServer(t, f.eng, &server.Options{Auth: server.NoAuthHandler{}})
	c := dial(t, srv.addr, testfw.Pick(env.Rand(), modernVersions()), nil)
	c.mustAuth("anyone", "anything")
	c.alive("a NoAuthHandler session")
}
