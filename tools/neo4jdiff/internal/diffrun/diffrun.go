// Package diffrun runs a bounded differential campaign: the same generated
// statement sequences against a reference database and against GoGraph, with
// every disagreement recorded.
//
// # Responsibility
//
// diffrun owns the campaign loop, the comparison of two [target.Outcome]s and
// the report. It does not generate statements ([gen]) and does not talk to a
// database ([target]).
//
// # The loop
//
// A campaign is a sequence of independent STATEMENT SEQUENCES. Each starts on
// two empty databases and a generator seeded with Config.Seed + its index, so
// any sequence is reproducible on its own. Within a sequence each statement is
// generated against the reference database's current state (Dinkel's
// state-aware generation), run on both databases, and compared. The sequence
// ends at the first statement that diverges, errors on either side or times out:
// after any of those the two states may differ, and every later statement
// would inherit the difference instead of exposing a new one.
//
// # What counts as agreement
//
// Two outcomes agree when both succeed with the same column names and the same
// MULTISET of canonical rows, or when both fail. Row order is not compared,
// so an ORDER BY difference is not detected. Error MESSAGES are not compared:
// only that both engines refused.
//
// A sum of integers that leaves Int64 is no divergence: Neo4j then returns a
// float, and GoGraph the exact integer, or an error when the total itself does
// not fit (rmp #4166). Such a statement is counted in Report.SumOverflows and
// ends its sequence, because the two databases may differ after it.
//
// # Concurrency
//
// [Run] drives everything from the calling goroutine; nothing here is safe for
// concurrent use.
package diffrun

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/canon"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/gen"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/target"
)

// Engine is one database under comparison.
type Engine interface {
	Reset(ctx context.Context) error
	Run(ctx context.Context, stmt string, timeout time.Duration) target.Outcome
}

// Reference is the reference database: an [Engine] whose state also drives the
// generator.
type Reference interface {
	Engine
	Snapshot(ctx context.Context) (target.Snapshot, error)
}

// Config bounds one campaign.
type Config struct {
	Seed                  int64
	Sequences             int
	StatementsPerSequence int
	MaxASTNodes           int64
	Budget                time.Duration
	StatementTimeout      time.Duration
	// BeforeGoGraph, when non-nil, is called with each statement before GoGraph
	// runs it. A GoGraph fault the runtime cannot recover from (a stack
	// overflow) kills the process, so a caller journals the statement here to
	// name it afterwards.
	BeforeGoGraph func(seq, index int, prefix []string, stmt string, ref target.Outcome) `json:"-"`
}

// The divergence kinds.
const (
	KindGoGraphPanic = "gograph-panic"
	// KindGoGraphCrash is a GoGraph fault that killed the process (for example
	// a stack overflow); the runtime cannot recover it, so only a caller that
	// isolates each sequence in a child process can report it.
	KindGoGraphCrash   = "gograph-crash"
	KindGoGraphOnlyErr = "gograph-error-only"
	KindRefOnlyErr     = "reference-error-only"
	KindColumns        = "columns"
	KindRows           = "rows"
)

// Side is one engine's outcome, as reported.
type Side struct {
	Error   string   `json:"error,omitempty"`
	Columns []string `json:"columns,omitempty"`
	Rows    []string `json:"rows,omitempty"`
}

// Divergence is one statement on which the two engines disagree.
type Divergence struct {
	Kind      string   `json:"kind"`
	Statement string   `json:"statement"`
	Prefix    []string `json:"prefix,omitempty"`
	Reference Side     `json:"reference"`
	GoGraph   Side     `json:"gograph"`
	Sequence  int      `json:"sequence"`
	SeqSeed   int64    `json:"sequenceSeed"`
	Index     int      `json:"index"`
}

// Report is a campaign's result.
type Report struct {
	Divergences      []Divergence  `json:"divergences"`
	Config           Config        `json:"config"`
	Elapsed          time.Duration `json:"elapsed"`
	Sequences        int           `json:"sequences"`
	Statements       int           `json:"statements"`
	Agreements       int           `json:"agreements"`
	BothErrors       int           `json:"bothErrors"`
	SumOverflows     int           `json:"sumOverflows"`
	Timeouts         int           `json:"timeouts"`
	GenerationAborts int           `json:"generationAborts"`
	BudgetExhausted  bool          `json:"budgetExhausted"`
}

// Compare classifies two outcomes. It returns "" when they agree.
func Compare(ref, gg target.Outcome) string {
	switch {
	case gg.Panicked:
		return KindGoGraphPanic
	case ref.Err != nil && gg.Err != nil:
		return ""
	case ref.Err == nil && gg.Err != nil:
		return KindGoGraphOnlyErr
	case ref.Err != nil && gg.Err == nil:
		return KindRefOnlyErr
	case !slices.Equal(ref.Columns, gg.Columns):
		return KindColumns
	case !slices.Equal(ref.Rows, gg.Rows):
		return KindRows
	default:
		return ""
	}
}

// numberLiteral matches a number of a canonical row.
var numberLiteral = regexp.MustCompile(`-?\d+(\.\d+)?(e[+-]?\d+)?`)

// sumOverflow reports whether a divergence is the known difference in the sum of integers
// that leaves Int64: GoGraph's error of sum(), or rows that agree when every integer is
// read as a float.
func sumOverflow(kind, stmt string, ref, gg target.Outcome) bool {
	if !strings.Contains(strings.ToLower(stmt), "sum(") {
		return false
	}
	switch kind {
	case KindGoGraphOnlyErr:
		return strings.Contains(gg.ErrorText(), "ArithmeticOverflow: sum() result exceeds Int64 range")
	case KindRows:
		return slices.Equal(asFloats(ref.Rows), asFloats(gg.Rows))
	}
	return false
}

// asFloats returns rows, sorted, with each number in the canonical form of a float.
func asFloats(rows []string) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = numberLiteral.ReplaceAllStringFunc(row, func(s string) string {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return s
			}
			return canon.Float(f)
		})
	}
	slices.Sort(out)
	return out
}

// SideOf reports an outcome.
func SideOf(o target.Outcome) Side { return side(o) }

func side(o target.Outcome) Side {
	return Side{Error: o.ErrorText(), Columns: o.Columns, Rows: o.Rows}
}

// Run executes one campaign. It stops after cfg.Sequences sequences or once
// cfg.Budget has elapsed, whichever comes first; a sequence in progress when
// the budget runs out is finished. An error from resetting or snapshotting a
// database aborts the campaign, since no later comparison would be sound.
func Run(ctx context.Context, cfg Config, ref Reference, gg Engine) (*Report, error) {
	rep := &Report{Config: cfg}
	start := time.Now()
	defer func() { rep.Elapsed = time.Since(start) }()
	for seq := 0; seq < cfg.Sequences; seq++ {
		if time.Since(start) >= cfg.Budget {
			rep.BudgetExhausted = true
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if err := runSequence(ctx, cfg, seq, ref, gg, rep); err != nil {
			return rep, err
		}
		rep.Sequences++
	}
	return rep, nil
}

// Merge adds o's counters and divergences to r.
func (r *Report) Merge(o *Report) {
	r.Divergences = append(r.Divergences, o.Divergences...)
	r.Statements += o.Statements
	r.Agreements += o.Agreements
	r.BothErrors += o.BothErrors
	r.SumOverflows += o.SumOverflows
	r.Timeouts += o.Timeouts
	r.GenerationAborts += o.GenerationAborts
}

// RunSequence runs sequence seq alone and returns its report. It is the unit
// a caller isolates in a child process.
func RunSequence(ctx context.Context, cfg Config, seq int, ref Reference, gg Engine) (*Report, error) {
	rep := &Report{Config: cfg, Sequences: 1}
	return rep, runSequence(ctx, cfg, seq, ref, gg, rep)
}

func runSequence(ctx context.Context, cfg Config, seq int, ref Reference, gg Engine, rep *Report) error {
	if err := errors.Join(ref.Reset(ctx), gg.Reset(ctx)); err != nil {
		return err
	}
	seqSeed := cfg.Seed + int64(seq)
	g := gen.New(seqSeed, cfg.MaxASTNodes)
	var prefix []string
	for i := 0; i < cfg.StatementsPerSequence; i++ {
		snap, err := ref.Snapshot(ctx)
		if err != nil {
			return err
		}
		stmt, genErr := g.Next(snap)
		if genErr != nil {
			// An abandoned statement ends the sequence; it is counted, not an error.
			rep.GenerationAborts++
			return nil //nolint:nilerr // a generator abort is counted, not a campaign error
		}
		ro := ref.Run(ctx, stmt, cfg.StatementTimeout)
		if cfg.BeforeGoGraph != nil {
			cfg.BeforeGoGraph(seq, i, prefix, stmt, ro)
		}
		go2 := gg.Run(ctx, stmt, cfg.StatementTimeout)
		rep.Statements++
		if ro.TimedOut || go2.TimedOut {
			rep.Timeouts++
			return nil
		}
		if kind := Compare(ro, go2); kind != "" {
			if sumOverflow(kind, stmt, ro, go2) {
				rep.SumOverflows++
				return nil
			}
			rep.Divergences = append(rep.Divergences, Divergence{
				Kind: kind, Statement: stmt, Prefix: slices.Clone(prefix),
				Reference: side(ro), GoGraph: side(go2),
				Sequence: seq, SeqSeed: seqSeed, Index: i,
			})
			return nil
		}
		if ro.Err != nil {
			// Both engines refused: agreement, and the sequence ends.
			rep.BothErrors++
			return nil //nolint:nilerr // a statement both engines refuse is a verdict, not a campaign error
		}
		rep.Agreements++
		prefix = append(prefix, stmt)
	}
	return nil
}
