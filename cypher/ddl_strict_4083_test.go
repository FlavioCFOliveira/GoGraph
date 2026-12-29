package cypher_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// run4083 returns the rows of q, or its error.
func run4083(t *testing.T, e *cypher.Engine, q string) (string, error) {
	t.Helper()
	r, err := e.RunInTx(t.Context(), q, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }()
	var rows []string
	for r.Next() {
		rows = append(rows, r.ValueAt(0).String())
	}
	return strings.Join(rows, " "), r.Err()
}

// TestAcceptedConstraintProtects_4083: a constraint that a statement creates protects the nodes
// and the property that the same text names in a query; a statement that is refused creates nothing.
func TestAcceptedConstraintProtects_4083(t *testing.T) {
	testfw.Begin(t).Parallel()
	accepted := 0
	for _, label := range []string{"Q", "`Q`", "`N|M`", "`a``b`", "`!Q`", "É", "1a", "MATCH", "N|M", "Q&R", "!Q", "%", "Q:R", "Q-R", "Q.R", "$Q", "'Q'", "Q {a: 1}", "\u00a0Q", "Q\xff", "`Q\xff`", "Q /* c */"} {
		for _, key := range []string{"i", "`i`", "`i.j`", "`5`", "i.j", "5", "i + 1", "null"} {
			for _, form := range []string{"CREATE CONSTRAINT c FOR (n:%s) REQUIRE n.%s IS UNIQUE", "CREATE CONSTRAINT c FOR (n:%s) REQUIRE n.%s IS :: STRING", "CREATE CONSTRAINT c ON (n:%s) ASSERT n.%s IS NOT NULL"} {
				part := cypher.NewScope(t) // 528 open graphs hold some 3 GiB
				e := cypher.NewEngine(lpgtest.StringFloat64(part))
				q := fmt.Sprintf(form, label, key)
				_, err := run4083(t, e, q)
				if shown, serr := run4083(t, e, "SHOW CONSTRAINTS"); serr != nil || (shown == "") != (err != nil) {
					t.Fatalf("%q: %v; SHOW CONSTRAINTS: %q, %v", q, err, shown, serr)
				}
				if err != nil {
					part.End()
					continue
				}
				accepted++
				wrong := fmt.Sprintf("CREATE (:%s {%s: 1}), (:%s {%s: 1})", label, key, label, key)
				if strings.Contains(form, "NOT NULL") {
					wrong = fmt.Sprintf("CREATE (:%s)", label)
				}
				if _, err := run4083(t, e, wrong); err == nil || !strings.Contains(strings.ToLower(err.Error()), "constraint") {
					t.Errorf("%q is accepted and protects nothing: %q gives %v", q, wrong, err)
				}
				part.End()
			}
		}
	}
	if accepted < 60 {
		t.Errorf("only %d statements were accepted", accepted)
	}
}

// TestStoreWithOddConstraint_4083: a store in which an earlier version left a constraint on a
// label named N|M opens, shows it, and can drop it, also by a generated name.
func TestStoreWithOddConstraint_4083(t *testing.T) {
	env := testfw.Begin(t)
	dir := env.TempDir()
	open := func(use func(e *cypher.Engine)) {
		t.Helper()
		o, err := store.OpenCtx(t.Context(), dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
		if err != nil {
			t.Fatal(err)
		}
		e := cypher.NewEngineWithOpened(o)
		use(e)
		if err := e.Close(); err != nil {
			t.Error(err)
		}
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	}
	must := func(e *cypher.Engine, q, want string) {
		t.Helper()
		if got, err := run4083(t, e, q); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", q, got, err, want)
		}
	}
	const show = "SHOW CONSTRAINTS YIELD name, labelsOrTypes WHERE any(l IN labelsOrTypes WHERE l CONTAINS '|') RETURN name"
	open(func(e *cypher.Engine) {
		// In backticks, the statement leaves what the unquoted one left.
		must(e, "CREATE CONSTRAINT c1 FOR (n:`N|M`) REQUIRE n.i IS UNIQUE", "")
		must(e, "CREATE CONSTRAINT FOR (n:`N|M`) REQUIRE n.j IS UNIQUE", "")
		must(e, "CREATE CONSTRAINT ok FOR (n:N) REQUIRE n.i IS NOT NULL", "")
	})
	open(func(e *cypher.Engine) {
		if got, err := run4083(t, e, show); err != nil || !strings.Contains(got, `"c1"`) || !strings.Contains(got, `"n|m_j_unique"`) || strings.Contains(got, "ok") {
			t.Errorf("%s: %q, %v", show, got, err)
		}
		must(e, "DROP CONSTRAINT c1", "")
		must(e, "DROP CONSTRAINT `n|m_j_unique`", "")
		must(e, show, "")
	})
	open(func(e *cypher.Engine) { must(e, "SHOW CONSTRAINTS", `"ok"`) })
}
