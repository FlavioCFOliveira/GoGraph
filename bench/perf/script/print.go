package script

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// indentUnit is one nesting level of the canonical form.
const indentUnit = "  "

// Print writes s in canonical form: every property as "key = value", the
// "---" line, then one item per line with two-space indentation per nesting
// level, literals as written, and labels re-quoted. Parse(Print(s)) yields a
// script equal to s apart from positions.
//
// Print validates s first and returns an error, writing nothing, when s could
// not be parsed back (an invalid name, an empty label, a literal whose text
// does not match its kind, a background item inside a parallel sequence).
func Print(w io.Writer, s *Script) error {
	if err := validate(s); err != nil {
		return err
	}
	var b strings.Builder
	for _, p := range s.Props {
		b.WriteString(p.Key)
		b.WriteString(" = ")
		if p.Sweep != nil {
			b.WriteString("sweep(" + p.Sweep.Column + ": " + strings.Join(p.Sweep.Values, ", ") + ")")
		} else {
			b.WriteString(p.Value)
		}
		b.WriteByte('\n')
	}
	b.WriteString(headerEnd + "\n")
	for _, n := range s.Body {
		printNode(&b, n, 0)
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("script: print: %w", err)
	}
	return nil
}

// FormatTask returns the canonical text of a task invocation without its
// "-" and "&" markers: Name or Name(key: value, ...).
func FormatTask(t *Task) string {
	if len(t.Params) == 0 {
		return t.Name
	}
	var b strings.Builder
	b.WriteString(t.Name)
	b.WriteByte('(')
	for i, p := range t.Params {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p.Key)
		b.WriteString(": ")
		b.WriteString(p.Value.Text)
	}
	b.WriteByte(')')
	return b.String()
}

// FormatRepeat returns the canonical text of a repetition suffix without its
// leading " : ", or "" for RepeatOnce.
func FormatRepeat(r Repeat) string {
	var s string
	switch r.Kind {
	case RepeatOnce:
		return ""
	case RepeatTimes:
		s = strconv.FormatInt(r.Times, 10)
	case RepeatExhaust:
		s = "*"
	case RepeatFor:
		s = r.For.Text
	case RepeatProp:
		s = "${" + r.Prop + "}"
	}
	if r.Rate != nil {
		unit := "/s"
		if r.Rate.PerMinute {
			unit = "/min"
		}
		s += " : " + r.Rate.Value.Text + unit
	}
	return s
}

func printNode(w *strings.Builder, n Node, depth int) {
	ind := strings.Repeat(indentUnit, depth)
	switch n := n.(type) {
	case *Task:
		w.WriteString(ind)
		if n.Disabled {
			w.WriteByte('-')
		}
		w.WriteString(FormatTask(n))
		if n.Background {
			w.WriteString(" &")
		}
		w.WriteByte('\n')
	case *Sequence:
		open, closeTok := "{", "}"
		if n.Parallel {
			open, closeTok = "[", "]"
		}
		if n.NoChildRecords {
			closeTok = ">"
		}
		w.WriteString(ind)
		if n.Disabled {
			w.WriteByte('-')
		}
		w.WriteString(open)
		if n.Label != "" {
			w.WriteByte(' ')
			w.WriteString(strconv.Quote(n.Label))
		}
		w.WriteByte('\n')
		for _, c := range n.Children {
			printNode(w, c, depth+1)
		}
		w.WriteString(ind)
		w.WriteString(closeTok)
		if r := FormatRepeat(n.Repeat); r != "" {
			w.WriteString(" : ")
			w.WriteString(r)
		}
		if n.Background {
			w.WriteString(" &")
		}
		w.WriteByte('\n')
	}
}

// validate reports the first reason s could not be printed and parsed back.
func validate(s *Script) error {
	if s == nil {
		return fmt.Errorf("script: print: nil script")
	}
	seen := make(map[string]bool, len(s.Props))
	for _, p := range s.Props {
		if !keyRe.MatchString(p.Key) || seen[p.Key] {
			return fmt.Errorf("script: print: invalid or duplicate property name %q", p.Key)
		}
		seen[p.Key] = true
		if p.Sweep == nil {
			if !printableValue(p.Value) || strings.HasPrefix(p.Value, "sweep(") {
				return fmt.Errorf("script: print: property %q has an unprintable value %q", p.Key, p.Value)
			}
			continue
		}
		if !keyRe.MatchString(p.Sweep.Column) || len(p.Sweep.Values) == 0 {
			return fmt.Errorf("script: print: property %q has an invalid sweep", p.Key)
		}
		for _, v := range p.Sweep.Values {
			if !printableValue(v) || strings.ContainsAny(v, ",()") {
				return fmt.Errorf("script: print: property %q has an unprintable sweep value %q", p.Key, v)
			}
		}
	}
	for _, n := range s.Body {
		if err := validateNode(n, 1, false); err != nil {
			return err
		}
	}
	return nil
}

func printableValue(v string) bool {
	return v != "" && v == strings.TrimSpace(v) && !strings.Contains(v, "\n")
}

func validateLiteral(l Literal) bool {
	switch l.Kind {
	case LitString:
		_, err := strconv.Unquote(l.Text)
		return err == nil && l.Text[0] == '"' && !strings.ContainsAny(l.Text, "\n")
	case LitBool:
		return l.Text == "true" || l.Text == "false"
	case LitInt, LitFloat, LitDuration:
		got, msg := classifyNumber(l.Text)
		return msg == "" && got.Kind == l.Kind
	default:
		return false
	}
}

func validateNode(n Node, depth int, parallel bool) error {
	switch n := n.(type) {
	case *Task:
		if !identRe.MatchString(n.Name) {
			return fmt.Errorf("script: print: invalid task name %q", n.Name)
		}
		if n.Background && parallel {
			return fmt.Errorf("script: print: background task %q inside a parallel sequence", n.Name)
		}
		keys := make(map[string]bool, len(n.Params))
		for _, p := range n.Params {
			if !identRe.MatchString(p.Key) || keys[p.Key] || !validateLiteral(p.Value) {
				return fmt.Errorf("script: print: task %q has an invalid parameter %q", n.Name, p.Key)
			}
			keys[p.Key] = true
		}
	case *Sequence:
		if depth > MaxDepth {
			return fmt.Errorf("script: print: sequences nested deeper than %d", MaxDepth)
		}
		if n.Background && parallel {
			return fmt.Errorf("script: print: background sequence inside a parallel sequence")
		}
		if err := validateRepeat(n.Repeat); err != nil {
			return err
		}
		for _, c := range n.Children {
			if err := validateNode(c, depth+1, n.Parallel); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("script: print: unknown node type %T", n)
	}
	return nil
}

func validateRepeat(r Repeat) error {
	switch r.Kind {
	case RepeatOnce:
		if r.Rate != nil {
			return fmt.Errorf("script: print: a rate needs a repetition count")
		}
		return nil
	case RepeatTimes:
		if r.Times < 0 {
			return fmt.Errorf("script: print: negative repetition count %d", r.Times)
		}
	case RepeatFor:
		if r.For.Kind != LitDuration || !validateLiteral(r.For) {
			return fmt.Errorf("script: print: invalid repetition duration %q", r.For.Text)
		}
	case RepeatProp:
		if !keyRe.MatchString(r.Prop) {
			return fmt.Errorf("script: print: invalid property name %q", r.Prop)
		}
	case RepeatExhaust:
	default:
		return fmt.Errorf("script: print: invalid repetition kind %d", r.Kind)
	}
	if r.Rate != nil {
		v, err := r.Rate.Value.Float()
		if (r.Rate.Value.Kind != LitInt && r.Rate.Value.Kind != LitFloat) || strings.HasPrefix(r.Rate.Value.Text, "-") ||
			!validateLiteral(r.Rate.Value) || err != nil || v <= 0 {
			return fmt.Errorf("script: print: invalid rate %q", r.Rate.Value.Text)
		}
	}
	return nil
}
