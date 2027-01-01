package parser

// call_noparen_doubled_backtick_3181_test.go — rmp #3181.
//
// A rewrite of the text, until rmp #4109, inserted "()" after the procedure name of an in-query
// CALL that omits it. Its name scanner stopped at the first closing backtick,
// so the doubled backtick of `a``b` (openCypher 9, tag 1.0.0-M23,
// grammar/basic-grammar.xml lines 773-780, EscapedSymbolicName: "Backticks are
// escaped with double backticks") ended the name early and the call failed to
// parse, while the same call with "()" parsed.

import (
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// zeroPositions clears every ast.Position reachable from v, so two ASTs that
// differ only in source offsets compare equal with reflect.DeepEqual.
func zeroPositions(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			zeroPositions(v.Elem())
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[ast.Position]() {
			if v.CanSet() {
				v.SetZero()
			}
			return
		}
		for i := range v.NumField() {
			if v.Field(i).CanSet() {
				zeroPositions(v.Field(i))
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			zeroPositions(v.Index(i))
		}
	}
}

func TestCallNoParenDoubledBacktickName(t *testing.T) {
	for _, tc := range []struct {
		name, noParen, paren, wantProc string
		wantNS                         []string
	}{
		{"procedure", "CALL ns.`a``b` YIELD x RETURN x", "CALL ns.`a``b`() YIELD x RETURN x", "a`b", []string{"ns"}},
		{"namespace", "CALL `n``s`.p YIELD x RETURN x", "CALL `n``s`.p() YIELD x RETURN x", "p", []string{"n`s"}},
		{"leading and trailing escapes", "CALL ns.```a``` YIELD x RETURN x", "CALL ns.```a```() YIELD x RETURN x", "`a`", []string{"ns"}},
		{"escape then dot", "CALL `a``b`.`c``d` YIELD x RETURN x", "CALL `a``b`.`c``d`() YIELD x RETURN x", "c`d", []string{"a`b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.noParen)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.noParen, err)
			}
			want, err := Parse(tc.paren)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.paren, err)
			}
			var call *ast.Call
			for n := range ast.Walk(got) {
				if c, ok := n.(*ast.Call); ok {
					call = c
				}
			}
			if call == nil || call.Procedure != tc.wantProc || !reflect.DeepEqual(call.Namespace, tc.wantNS) {
				t.Fatalf("Parse(%q): call = %+v, want procedure %q in namespace %q", tc.noParen, call, tc.wantProc, tc.wantNS)
			}
			zeroPositions(reflect.ValueOf(&got).Elem())
			zeroPositions(reflect.ValueOf(&want).Elem())
			if !reflect.DeepEqual(got, want) {
				t.Errorf("ASTs differ:\n no parens: %s\n parens:    %s", ast.Print(got), ast.Print(want))
			}
		})
	}
}
