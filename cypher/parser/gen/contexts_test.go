package gen

import (
	"reflect"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// parse reads text with the contexts of c and returns its tree.
func parse(text string, c *Contexts) IScriptContext {
	lexer := NewCypherLexer(antlr.NewInputStream(text))
	p := NewCypherParser(antlr.NewCommonTokenStream(lexer, antlr.TokenDefaultChannel))
	p.RemoveErrorListeners()
	p.Contexts = c
	return p.Script()
}

// contextsIn returns the contexts of a tree, each one time.
func contextsIn(t *testing.T, tree antlr.Tree) map[antlr.Tree]bool {
	t.Helper()
	all := map[antlr.Tree]bool{}
	var walk func(antlr.Tree)
	walk = func(n antlr.Tree) {
		if _, ok := n.(antlr.ParserRuleContext); ok {
			if all[n] {
				t.Fatalf("%T stands twice in the tree", n)
			}
			all[n] = true
		}
		for _, c := range n.GetChildren() {
			walk(c)
		}
	}
	walk(tree)
	return all
}

// assertIdle checks that every context c keeps is zero, and that c counts them.
func assertIdle(t *testing.T, c *Contexts) {
	t.Helper()
	n := 0
	for rule, l := range c.lists {
		if l == nil {
			continue
		}
		v := reflect.ValueOf(l).Elem()
		if used := v.FieldByName("used").Int(); used != 0 {
			t.Errorf("rule %d: %d contexts in use", rule, used)
		}
		kept := v.FieldByName("kept")
		n += kept.Len()
		for i := range kept.Len() {
			if !kept.Index(i).Elem().IsZero() {
				t.Fatalf("rule %d: an idle context refers to something: %v", rule, kept.Index(i).Elem())
			}
		}
	}
	if n != c.kept || n > MaxKeptContexts {
		t.Errorf("%d contexts kept, counted %d, limit %d", n, c.kept, MaxKeptContexts)
	}
}

// TestContextsAreUsedAgain checks that a second parse takes the contexts of the first,
// and that the tree has each one in one place.
func TestContextsAreUsedAgain(t *testing.T) {
	_ = testfw.Begin(t)
	const text = "MATCH (n:Person {id: 1})-[r:KNOWS]->(m) WHERE n.age > 30 AND NOT m.x IN [1, 2] RETURN n.name AS a, count(*)"
	c := new(Contexts)
	want := antlr.TreesStringTree(parse(text, nil), nil, NewCypherParser(nil))
	first := contextsIn(t, parse(text, c))
	if len(first) != c.kept {
		t.Fatalf("%d contexts in the tree, %d kept", len(first), c.kept)
	}
	c.Reset()
	assertIdle(t, c)
	tree := parse(text, c)
	for n := range contextsIn(t, tree) {
		if !first[n] {
			t.Fatalf("%T is new", n)
		}
	}
	if got := antlr.TreesStringTree(tree, nil, NewCypherParser(nil)); got != want {
		t.Errorf("tree with used contexts:\n%s\nwith new ones:\n%s", got, want)
	}
}

// TestContextsKeepABoundedNumber checks the limit after a long statement, whose tree has
// more contexts than are kept.
func TestContextsKeepABoundedNumber(t *testing.T) {
	_ = testfw.Begin(t)
	text := "RETURN [0"
	for range MaxKeptContexts / 4 {
		text += ", 1"
	}
	text += "]"
	c := new(Contexts)
	for range 2 {
		if n := len(contextsIn(t, parse(text, c))); n <= MaxKeptContexts {
			t.Fatalf("only %d contexts: the case proves nothing", n)
		}
		c.Reset()
		if c.kept != MaxKeptContexts {
			t.Errorf("%d contexts kept, want %d", c.kept, MaxKeptContexts)
		}
		assertIdle(t, c)
	}
}

// TestEveryRuleTakesItsContextFromThePool checks each constructor of the generated parser,
// so that a new generation without the step of scripts/fix-antlr-gen.py fails here.
func TestEveryRuleTakesItsContextFromThePool(t *testing.T) {
	_ = testfw.Begin(t)
	p := NewCypherParser(nil)
	p.Contexts = new(Contexts)
	v := reflect.ValueOf(p)
	names := p.GetRuleNames()
	if len(names) < 90 {
		t.Fatalf("only %d rules", len(names))
	}
	p.SetTokenStream(antlr.NewCommonTokenStream(NewCypherLexer(antlr.NewInputStream("")), antlr.TokenDefaultChannel))
	p.RemoveErrorListeners()
	for rule, name := range names {
		method := v.MethodByName(string(name[0]-'a'+'A') + name[1:])
		if !method.IsValid() {
			t.Fatalf("no method for the rule %s", name)
		}
		p.GetTokenStream().Seek(0)
		func() {
			// It finds no token of the rule. Its context is made before that, whatever follows.
			defer func() { _ = recover() }()
			method.Call(nil)
		}()
		if rule >= len(p.Contexts.lists) || p.Contexts.lists[rule] == nil {
			t.Errorf("the rule %s made its context itself", name)
		}
	}
}
