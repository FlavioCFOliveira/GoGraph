package funcs_test

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPartsOfStringsAreCopied_4123: a short result of a string function does not keep the long
// string it was cut from. A value counts for the limits of memory with its own length, so one
// letter out of trim() or split() held 512 KiB that nobody counted.
func TestPartsOfStringsAreCopied_4123(t *testing.T) {
	testfw.Begin(t)
	spaces := strings.Repeat(" ", 1<<16)
	str := func(s string) expr.Value { return expr.StringValue(s) }
	for _, tc := range []struct {
		name string
		args []expr.Value
	}{
		{"trim", []expr.Value{str(spaces + "a" + spaces)}},
		{"ltrim", []expr.Value{str(spaces + "a")}},
		{"rtrim", []expr.Value{str("a" + spaces)}},
		{"split", []expr.Value{str(strings.Repeat("ab,", 1<<14)), str(",")}},
		{"split", []expr.Value{str(strings.Repeat("ab", 1<<14)), str("")}},
		{"left", []expr.Value{str("a" + spaces), expr.IntegerValue(1)}},
		{"right", []expr.Value{str(spaces + "a"), expr.IntegerValue(1)}},
		{"substring", []expr.Value{str(spaces + "a"), expr.IntegerValue(1 << 16)}},
		{"substring", []expr.Value{str(spaces + "ab"), expr.IntegerValue(1 << 16), expr.IntegerValue(1)}},
		{"replace", []expr.Value{str(spaces + "a"), str(" "), str("")}},
		{"tolower", []expr.Value{str(spaces + "a")}},
	} {
		source := string(tc.args[0].(expr.StringValue))
		from := uintptr(unsafe.Pointer(unsafe.StringData(source))) //nolint:gosec // G103: only the address is compared
		var parts []expr.Value
		switch v := mustCall(t, tc.name, tc.args...).(type) {
		case expr.ListValue:
			parts = v
		default:
			parts = []expr.Value{v}
		}
		for _, p := range parts {
			s, ok := p.(expr.StringValue)
			if !ok {
				t.Fatalf("%s gives %v", tc.name, p)
			}
			at := uintptr(unsafe.Pointer(unsafe.StringData(string(s)))) //nolint:gosec // G103: only the address is compared
			if len(s) > 0 && len(source)-len(s) > 32 && at >= from && at < from+uintptr(len(source)) {
				t.Errorf("%s: a part of %d bytes keeps a string of %d", tc.name, len(s), len(source))
				break
			}
		}
	}
	if got := mustCall(t, "trim", str(" \t ab c \n")); got != str("ab c") {
		t.Errorf("trim gives %q", got)
	}
}
