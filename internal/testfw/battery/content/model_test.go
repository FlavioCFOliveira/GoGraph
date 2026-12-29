package content_test

// The model: the states of the writers, and what a snapshot shows of them.

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// hubs is the number of nodes that all writers share.
const hubs = 3

// params are the parameters of a statement.
type params = map[string]expr.Value

// runner runs a statement on an engine, a session or a transaction.
type runner func(q string, p params) (*cypher.Result, error)

func integer(n int) expr.Value { return expr.IntegerValue(n) }

// toInt returns v as an int, or -1<<40 for any other value, which no model holds.
func toInt(v expr.Value) int {
	if i, ok := v.(expr.IntegerValue); ok {
		return int(i)
	}
	return -1 << 40
}

func toText(v expr.Value) string {
	s, _ := v.(expr.StringValue)
	return string(s)
}

// rows drains the statement q.
func rows(run runner, q string, p params) ([][]expr.Value, error) {
	res, err := run(q, p)
	if err != nil {
		return nil, err
	}
	var out [][]expr.Value
	for res.Next() {
		row := make([]expr.Value, len(res.Columns()))
		for i := range row {
			row[i] = res.ValueAt(i)
		}
		out = append(out, row)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, err
	}
	return out, nil
}

// canon renders v so that two values have one text only when they are the same value of the
// same type; floats by their bits.
func canon(v expr.Value) string {
	switch x := v.(type) {
	case expr.ListValue:
		parts := make([]string, len(x))
		for i := range x {
			parts[i] = canon(x[i])
		}
		return "[" + strings.Join(parts, ",") + "]"
	case expr.FloatValue:
		return fmt.Sprintf("F%x", math.Float64bits(float64(x)))
	}
	return strings.TrimPrefix(fmt.Sprintf("%T", v), "expr.") + ":" + v.String()
}

func canonProps(m map[string]expr.Value) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, " %s=%s", k, canon(m[k]))
	}
	return b.String()
}

// sortedRows renders rows as sorted text.
func sortedRows(rs [][]expr.Value) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		p := make([]string, len(r))
		for j := range r {
			p[j] = canon(r[j])
		}
		out[i] = strings.Join(p, "|")
	}
	slices.Sort(out)
	return out
}

// item is a node of a writer. An item in a state is never changed: a change copies it.
type item struct {
	labels uint8 // a bit for each of itemLabels
	props  params
}

// itemLabels are the labels an item may have beside :N.
var itemLabels = [...]string{"D", "A", "B"}

const labelD = 1 // the label of the UNIQUE constraint on u

// link is a relationship of a writer.
type link struct {
	typ      string
	from, to int // an item, or -1-h for hub h
	props    params
}

func itemLine(id int, labels uint8, props params) string {
	return fmt.Sprintf("N%d labels %d%s", id, labels, canonProps(props))
}

func linkLine(id int, typ string, from, to int, props params) string {
	return fmt.Sprintf("R%d %s %d->%d%s", id, typ, from, to, canonProps(props))
}

// state is the content of one writer after one of its commits. It is not changed once it is
// in a history.
type state struct {
	items map[int]*item
	links map[int]*link
	inc   [hubs]int64 // what the writer has added to the counter of each hub

	once sync.Once
	text string
}

func newState() *state { return &state{items: map[int]*item{}, links: map[int]*link{}} }

func (s *state) clone() *state {
	return &state{items: maps.Clone(s.items), links: maps.Clone(s.links), inc: s.inc}
}

// render returns the content as sorted lines. The counters of the hubs are not in it.
func (s *state) render() string {
	out := make([]string, 0, len(s.items)+len(s.links))
	for id, it := range s.items {
		out = append(out, itemLine(id, it.labels, it.props))
	}
	for id, l := range s.links {
		out = append(out, linkLine(id, l.typ, l.from, l.to, l.props))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// content is render of a state that no longer changes.
func (s *state) content() string {
	s.once.Do(func() { s.text = s.render() })
	return s.text
}

func (s *state) setItem(id int, f func(*item)) {
	if it := s.items[id]; it != nil {
		c := &item{labels: it.labels, props: maps.Clone(it.props)}
		f(c)
		s.items[id] = c
	}
}

func (s *state) setLink(id int, f func(*link)) {
	if l := s.links[id]; l != nil {
		c := *l
		c.props = maps.Clone(l.props)
		f(&c)
		s.links[id] = &c
	}
}

func (s *state) dropItem(id int) {
	delete(s.items, id)
	maps.DeleteFunc(s.links, func(_ int, l *link) bool { return l.from == id || l.to == id })
}

// holdsTwice reports whether two items with label D have one value of u.
func (s *state) holdsTwice() bool {
	seen := map[string]bool{}
	for _, it := range s.items {
		v, ok := it.props["u"]
		if !ok || it.labels&labelD == 0 {
			continue
		}
		if seen[canon(v)] {
			return true
		}
		seen[canon(v)] = true
	}
	return false
}

// difference lists up to max lines that only one of the two texts has.
func difference(want, got string, limit int) (text string, lines int) {
	count := func(s string) map[string]int {
		m := map[string]int{}
		for l := range strings.SplitSeq(s, "\n") {
			m[l]++
		}
		return m
	}
	a, b := count(want), count(got)
	var out []string
	for l, n := range a {
		if b[l] < n {
			out = append(out, "  missing: "+clip(l))
		}
	}
	for l, n := range b {
		if a[l] < n {
			out = append(out, "  extra:   "+clip(l))
		}
	}
	slices.Sort(out)
	lines = len(out)
	if lines > limit {
		out = append(out[:limit], fmt.Sprintf("  and %d more", lines-limit))
	}
	return strings.Join(out, "\n"), lines
}

func clip(s string) string {
	if len(s) > 240 {
		return fmt.Sprintf("%s… (%d bytes)", s[:200], len(s))
	}
	return s
}

// history is the states of one writer: hist[acked] is the last acknowledged one, and those
// after it are commits of which nobody knows yet whether they were made. A state that turned
// out not to be made stays in place, so that a reader's positions stay valid, and is marked.
type history struct {
	mu     sync.Mutex
	states []*state
	base   int // position of states[0]
	acked  int // position of the last acknowledged state
}

// keepStates bounds a history; readers look back at most readBack positions.
const (
	keepStates = 4000
	readBack   = 1500
)

func (h *history) last() *state {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.states[h.acked-h.base]
}

// offer adds a state that a commit under way would make.
func (h *history) offer(s *state) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.states = append(h.states, s)
}

// settle makes s the acknowledged state.
func (h *history) settle(s *state) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.states = append(h.states, s)
	if len(h.states) > keepStates {
		cut := len(h.states) - keepStates/2
		h.states = slices.Clone(h.states[cut:])
		h.base += cut
	}
	h.acked = h.base + len(h.states) - 1
}

// bounds returns the position of the acknowledged state and the end of the history.
func (h *history) bounds() (acked, end int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acked, h.base + len(h.states)
}

func (h *history) between(from, to int) []*state {
	h.mu.Lock()
	defer h.mu.Unlock()
	lo, hi := max(0, from-h.base), min(len(h.states), to-h.base)
	return slices.Clone(h.states[min(lo, hi):hi])
}

// shown is what one snapshot shows.
type shown struct {
	content []string // of each writer
	hubs    [hubs]int64
}

// view reads the whole content of the writers through run, which must read one snapshot. The
// relationships are read from both ends and the counts by counters and by rows.
func view(run runner, writers int) (*shown, error) {
	lines := make([][]string, writers)
	add := func(w int, l string) error {
		if w < 0 || w >= writers {
			return fmt.Errorf("content of no writer: %s", clip(l))
		}
		lines[w] = append(lines[w], l)
		return nil
	}
	rs, err := rows(run, "MATCH (n:N) RETURN n.w, n.i, labels(n), properties(n)", nil)
	if err != nil {
		return nil, err
	}
	nodes, withD := len(rs), 0
	for _, r := range rs {
		bits := labelBits(r[2])
		if bits&labelD != 0 {
			withD++
		}
		if err := add(toInt(r[0]), itemLine(toInt(r[1]), bits, mapOf(r[3]))); err != nil {
			return nil, err
		}
	}
	const back = " RETURN r.rid, type(r), a.i, b.i, b.h, properties(r), r.w"
	out, types := map[int]string{}, map[string]int{}
	if rs, err = rows(run, "MATCH (a:N)-[r]->(b)"+back, nil); err != nil {
		return nil, err
	}
	for _, r := range rs {
		id, l := linkRow(r)
		if _, twice := out[id]; twice {
			return nil, fmt.Errorf("one scan shows relationship %d twice", id)
		}
		out[id] = l
		types[toText(r[1])]++
		if err := add(toInt(r[6]), l); err != nil {
			return nil, err
		}
	}
	in := map[int]string{}
	for _, q := range []string{"MATCH (b:H)<-[r]-(a:N)" + back, "MATCH (b:N)<-[r]-(a)" + back} {
		if rs, err = rows(run, q, nil); err != nil {
			return nil, err
		}
		for _, r := range rs {
			id, l := linkRow(r)
			if _, twice := in[id]; twice {
				return nil, fmt.Errorf("the ends show relationship %d twice", id)
			}
			in[id] = l
		}
	}
	if !maps.Equal(out, in) {
		d, _ := difference(joined(out), joined(in), 12)
		return nil, fmt.Errorf("the relationships differ by the end they are read from:\n%s", d)
	}
	for _, c := range []struct {
		q    string
		want int
	}{
		{"MATCH (n:N) RETURN count(n)", nodes},
		{"MATCH (n:D) RETURN count(n)", withD},
		{"MATCH ()-[r:R]->() RETURN count(r)", types["R"]},
		{"MATCH ()-[r:S]->() RETURN count(r)", types["S"]},
		{"MATCH (:N)-[r:R]->() RETURN count(r)", types["R"]},
	} {
		rs, err := rows(run, c.q, nil)
		if err != nil {
			return nil, err
		}
		if got := toInt(rs[0][0]); got != c.want {
			return nil, fmt.Errorf("%s gives %d, the rows are %d", c.q, got, c.want)
		}
	}
	s := &shown{content: make([]string, writers)}
	if rs, err = rows(run, "MATCH (h:H) RETURN h.h, h.c", nil); err != nil {
		return nil, err
	}
	if len(rs) != hubs {
		return nil, fmt.Errorf("%d hubs, want %d", len(rs), hubs)
	}
	for _, r := range rs {
		s.hubs[toInt(r[0])] = int64(toInt(r[1]))
	}
	for w := range lines {
		sort.Strings(lines[w])
		s.content[w] = strings.Join(lines[w], "\n")
	}
	return s, nil
}

// viewWriter reads the content of writer w alone.
func viewWriter(run runner, w int) (string, error) {
	p := params{"w": integer(w)}
	rs, err := rows(run, "MATCH (n:N) WHERE n.w = $w RETURN n.i, labels(n), properties(n)", p)
	if err != nil {
		return "", err
	}
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, itemLine(toInt(r[0]), labelBits(r[1]), mapOf(r[2])))
	}
	if rs, err = rows(run, "MATCH (a:N)-[r]->(b) WHERE a.w = $w RETURN r.rid, type(r), a.i, b.i, b.h, properties(r)", p); err != nil {
		return "", err
	}
	for _, r := range rs {
		_, l := linkRow(r)
		out = append(out, l)
	}
	sort.Strings(out)
	return strings.Join(out, "\n"), nil
}

func joined(m map[int]string) string {
	return strings.Join(slices.Sorted(maps.Values(m)), "\n")
}

func mapOf(v expr.Value) params {
	m, _ := v.(expr.MapValue)
	return m
}

func labelBits(v expr.Value) (bits uint8) {
	l, _ := v.(expr.ListValue)
	for _, x := range l {
		if i := slices.Index(itemLabels[:], toText(x)); i >= 0 {
			bits |= 1 << i
		}
	}
	return bits
}

// linkRow reads the columns r.rid, type(r), a.i, b.i, b.h, properties(r).
func linkRow(r []expr.Value) (id int, line string) {
	to := toInt(r[3])
	if h, ok := r[4].(expr.IntegerValue); ok {
		to = -1 - int(h)
	}
	id = toInt(r[0])
	return id, linkLine(id, toText(r[1]), toInt(r[2]), to, mapOf(r[5]))
}

// choose returns the states of the histories, one for each and between the positions from and
// to, that s shows and whose sums are the counters of the hubs.
func choose(hs []*history, from, to []int, s *shown) ([]*state, error) {
	sums := map[[hubs]int64][]*state{{}: nil}
	for i, h := range hs {
		cands := h.between(from[i], to[i])
		var fit []*state
		seen := map[*state]bool{}
		for _, c := range cands {
			if !seen[c] && c.content() == s.content[i] {
				fit = append(fit, c)
			}
			seen[c] = true
		}
		if len(fit) == 0 {
			best, fewest := "", math.MaxInt
			for _, c := range cands {
				if d, n := difference(c.content(), s.content[i], 20); n < fewest {
					best, fewest = d, n
				}
			}
			return nil, fmt.Errorf("writer %d: none of %d possible states is what the store shows; the closest differs in %d lines:\n%s", i, len(cands), fewest, best)
		}
		next := map[[hubs]int64][]*state{}
		for sum, chosen := range sums {
			for _, c := range fit {
				t := sum
				for k := range t {
					t[k] += c.inc[k]
				}
				if _, ok := next[t]; !ok {
					next[t] = append(slices.Clone(chosen), c)
				}
			}
		}
		sums = next
	}
	chosen, ok := sums[s.hubs]
	if !ok {
		return nil, fmt.Errorf("the hubs count %v, and no choice of the states the store shows adds up to that (%d sums)", s.hubs, len(sums))
	}
	return chosen, nil
}
