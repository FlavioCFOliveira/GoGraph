package report

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// Mount describes the filesystem holding a directory. MountPoint and FSType
// are empty where the platform does not report them; FSID identifies the
// filesystem, so two directories with equal FSIDs share a mount.
//
// A Mount is plain data, safe for concurrent reads.
type Mount struct {
	Path       string `json:"path"`
	MountPoint string `json:"mount_point"`
	FSType     string `json:"fs_type"`
	FSID       string `json:"fsid"`
}

// CoreClasses is the performance/efficiency core split; zero means unknown,
// never homogeneous (bench/contention/observatory.go, readCoreClasses).
//
// CoreClasses is a plain value, safe for concurrent reads.
type CoreClasses struct {
	Performance int `json:"performance"`
	Efficiency  int `json:"efficiency"`
}

// Header describes a run before it executes (Lucene §11 #16: Config.printProps,
// Benchmark.exec): what it runs, with which properties, on which code, machine
// and storage. Status, Error, the fixtures, LoadAvgEnd and GOGCEnd are
// completed at close.
//
// Commit and Dirty come from the binary's VCS build settings, or, when the
// binary carries none (go run, go test), from read-only git in the module's
// own repository, located from this package's source path at build time and
// never from the working directory (a -trimpath build has no such path and
// reports unknown); CommitSource names which ("buildinfo", "git" or
// "unknown"). CPU is the processor model as go test prints it on its "cpu:"
// line ("" where the platform does not report it). Dirty is null
// when unknown, never a guessed false. GOGC and GOGCEnd are the effective
// garbage-collection percentages at the start and at the close as the runtime
// reports them ("off" when disabled), so a task that changes it is visible.
// ClockResolutionNs is the smallest positive difference between consecutive
// monotonic clock readings observed at start-up and ClockReadNs the mean cost
// of one reading: every timing is a difference of two readings, so it is
// quantised to ClockResolutionNs. LatencyRelError is the bound of the
// relative error of every latency quantile: 0, since every quantile is the
// exact nearest-rank value of the complete sample set (stats.Samples).
//
// A Header is plain data: safe for concurrent reads, not for concurrent
// mutation.
type Header struct {
	Script       string          `json:"script"`
	ScriptSHA256 string          `json:"script_sha256"`
	Tree         string          `json:"tree"`
	Properties   []perf.Property `json:"properties"`
	Commit       string          `json:"commit"`
	Dirty        *bool           `json:"dirty"`
	CommitSource string          `json:"commit_source"`
	GoVersion    string          `json:"go_version"`
	GOOS         string          `json:"goos"`
	GOARCH       string          `json:"goarch"`
	CPU          string          `json:"cpu"`
	GOMAXPROCS   int             `json:"gomaxprocs"`
	NumCPU       int             `json:"num_cpu"`
	CoreClasses  CoreClasses     `json:"core_classes"`
	GOGC         string          `json:"gogc"`
	GOGCEnd      string          `json:"gogc_end"`
	GOMEMLIMIT   int64           `json:"gomemlimit"`
	DataDir      Mount           `json:"data_dir"`
	OutDir       Mount           `json:"out_dir"`
	FsyncLatency string          `json:"fsync_latency"`
	Fixtures     map[string]any  `json:"fixtures"`
	Annotations  map[string]any  `json:"annotations"`
	LoadAvgStart []float64       `json:"load_avg_start"`
	LoadAvgEnd   []float64       `json:"load_avg_end"`
	ClockResNs   int64           `json:"clock_resolution_ns"`
	ClockReadNs  float64         `json:"clock_read_ns"`
	LatencyError float64         `json:"latency_rel_error"`
	Started      time.Time       `json:"started"`
	Status       string          `json:"status"`
	Error        string          `json:"error,omitempty"`
}

// HeaderKeys lists every JSON key of a header, in order.
var HeaderKeys = []string{
	"script", "script_sha256", "tree", "properties", "commit", "dirty", "commit_source", "go_version", "goos", "goarch",
	"cpu", "gomaxprocs", "num_cpu", "core_classes", "gogc", "gogc_end", "gomemlimit", "data_dir", "out_dir", "fsync_latency",
	"fixtures", "annotations", "load_avg_start", "load_avg_end", "clock_resolution_ns", "clock_read_ns",
	"latency_rel_error", "started", "status",
}

func collectHeader(opts *Options, tree, sum string) Header {
	h := Header{
		Script:       opts.Plan.Name(),
		ScriptSHA256: sum,
		Tree:         tree,
		Properties:   opts.Plan.Properties(),
		Commit:       "unknown",
		CommitSource: "unknown",
		GoVersion:    runtime.Version(),
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		CPU:          cpuModel(),
		GOMAXPROCS:   runtime.GOMAXPROCS(0),
		NumCPU:       runtime.NumCPU(),
		CoreClasses:  coreClasses(),
		GOGC:         EffectiveGOGC(),
		GOMEMLIMIT:   debug.SetMemoryLimit(-1),
		DataDir:      StatMount(opts.DataDir),
		OutDir:       StatMount(opts.Dir),
		FsyncLatency: "not declared",
		Fixtures:     map[string]any{},
		Annotations:  map[string]any{},
		LoadAvgStart: LoadAvg(),
		LatencyError: 0,
		Started:      time.Now().UTC(),
		Status:       "running",
	}
	h.ClockResNs, h.ClockReadNs = MeasureClock()
	var settings []debug.BuildSetting
	if bi, ok := debug.ReadBuildInfo(); ok {
		settings = bi.Settings
	}
	h.Commit, h.Dirty, h.CommitSource = commitOf(settings, moduleDir())
	var fsync []string
	for _, p := range h.Properties {
		if p.Name == "fsync.latency" || p.Name == "fsync.seed" {
			fsync = append(fsync, p.Name+"="+strings.Join(p.Values, ","))
		}
	}
	if len(fsync) > 0 {
		h.FsyncLatency = strings.Join(fsync, " ")
	}
	return h
}

// moduleDir returns the root of the module this package was built from, from
// the absolute source path the compiler recorded for this file, or "" when
// the build recorded none (-trimpath).
func moduleDir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return ""
	}
	// file is <module>/bench/perf/report/header.go.
	return filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file))))
}

// commitOf returns the commit, dirty state and their source: the VCS build
// settings when present, else read-only git in dir (the module's repository),
// else unknown with a nil dirty state.
func commitOf(settings []debug.BuildSetting, dir string) (string, *bool, string) {
	i := slices.IndexFunc(settings, func(s debug.BuildSetting) bool { return s.Key == "vcs.revision" })
	if i >= 0 {
		var dirty *bool
		if j := slices.IndexFunc(settings, func(s debug.BuildSetting) bool { return s.Key == "vcs.modified" }); j >= 0 {
			d := settings[j].Value == "true"
			dirty = &d
		}
		return settings[i].Value, dirty, "buildinfo"
	}
	if dir == "" {
		return "unknown", nil, "unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rev, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output() //nolint:gosec // G204: read-only git on the working tree
	if err != nil {
		return "unknown", nil, "unknown"
	}
	// The same test as the go command's vcs.modified: any porcelain output.
	st, err := exec.CommandContext(ctx, "git", "-C", dir, "status", "--porcelain").Output() //nolint:gosec // G204: read-only git on the working tree
	if err != nil {
		return strings.TrimSpace(string(rev)), nil, "git"
	}
	d := len(bytes.TrimSpace(st)) > 0
	return strings.TrimSpace(string(rev)), &d, "git"
}

// EffectiveGOGC returns the garbage-collection percentage in force, as
// debug.SetGCPercent reports it ("off" when disabled). It sets the value it
// read straight back, so the setting is unchanged.
func EffectiveGOGC() string {
	p := debug.SetGCPercent(100)
	debug.SetGCPercent(p)
	if p < 0 {
		return "off"
	}
	return strconv.Itoa(p)
}

// MeasureClock returns the smallest positive difference between consecutive
// monotonic clock readings over a short sampling loop, and the mean cost of
// one reading in nanoseconds.
func MeasureClock() (resolutionNs int64, readNs float64) {
	const reads = 1 << 16
	resolutionNs = int64(time.Hour)
	prev := time.Now()
	start := prev
	for range reads {
		now := time.Now()
		if d := now.Sub(prev).Nanoseconds(); d > 0 && d < resolutionNs {
			resolutionNs = d
		}
		prev = now
	}
	return resolutionNs, float64(prev.Sub(start).Nanoseconds()) / reads
}

// dirtyText renders a dirty state.
func dirtyText(d *bool) string {
	if d == nil {
		return "unknown"
	}
	return strconv.FormatBool(*d)
}

// StatMount describes the filesystem holding path; an empty or unreadable
// path yields a Mount with only Path set.
func StatMount(path string) Mount {
	m := Mount{Path: path}
	if path == "" {
		return m
	}
	if abs, err := filepath.Abs(path); err == nil {
		m.Path = abs
	}
	statMount(&m)
	return m
}

// Text renders the header as "key: value" lines for the terminal.
func (h *Header) Text() string {
	var b strings.Builder
	w := func(k string, v any) { fmt.Fprintf(&b, "%-14s %v\n", k+":", v) }
	w("script", h.Script)
	w("script sha256", h.ScriptSHA256)
	w("commit", h.Commit+" (dirty: "+dirtyText(h.Dirty)+", from "+h.CommitSource+")")
	w("go", h.GoVersion+" "+h.GOOS+"/"+h.GOARCH)
	w("cpu", h.CPU)
	w("cpus", fmt.Sprintf("GOMAXPROCS=%d NumCPU=%d perf=%d eff=%d", h.GOMAXPROCS, h.NumCPU, h.CoreClasses.Performance, h.CoreClasses.Efficiency))
	w("memory", fmt.Sprintf("GOGC=%s GOMEMLIMIT=%d", h.GOGC, h.GOMEMLIMIT))
	w("clock", fmt.Sprintf("resolution %d ns, read %s ns", h.ClockResNs, strconv.FormatFloat(h.ClockReadNs, 'f', -1, 64)))
	w("latency", fmt.Sprintf("exact nearest-rank quantiles of every sample (relative error %s)", strconv.FormatFloat(h.LatencyError, 'f', -1, 64)))
	w("data dir", fmt.Sprintf("%s (%s %s)", h.DataDir.Path, h.DataDir.MountPoint, h.DataDir.FSType))
	w("out dir", fmt.Sprintf("%s (%s %s)", h.OutDir.Path, h.OutDir.MountPoint, h.OutDir.FSType))
	w("fsync", h.FsyncLatency)
	w("load avg", h.LoadAvgStart)
	for _, p := range h.Properties {
		v := strings.Join(p.Values, ", ")
		if p.Column != "" {
			v = "sweep(" + p.Column + ": " + v + ")"
		}
		if !p.Set {
			v += " (default)"
		}
		w("property", p.Name+" = "+v)
	}
	b.WriteString("---\n")
	b.WriteString(h.Tree)
	b.WriteString("---\n")
	return b.String()
}

// benchConfig returns the configuration lines that precede bench.txt's
// benchmark lines: lower-case keys without spaces, as the Go benchmark format
// requires, the processor model on a "cpu:" line as go test writes it.
func (h *Header) benchConfig() [][2]string {
	kv := [][2]string{
		{"goos", h.GOOS}, {"goarch", h.GOARCH}, {"cpu", h.CPU}, {"pkg", "github.com/FlavioCFOliveira/GoGraph/bench/perf"},
		{"script", h.Script}, {"script-sha256", h.ScriptSHA256}, {"commit", h.Commit},
		{"dirty", dirtyText(h.Dirty)}, {"commit-source", h.CommitSource}, {"go", h.GoVersion},
		{"gomaxprocs", strconv.Itoa(h.GOMAXPROCS)}, {"numcpu", strconv.Itoa(h.NumCPU)},
		{"gogc", h.GOGC}, {"gomemlimit", strconv.FormatInt(h.GOMEMLIMIT, 10)}, {"fsync", h.FsyncLatency},
		{"clock-resolution-ns", strconv.FormatInt(h.ClockResNs, 10)},
		{"latency-rel-error", strconv.FormatFloat(h.LatencyError, 'f', -1, 64)},
	}
	if h.CPU == "" { // as go test, no "cpu:" line when the model is unknown
		kv = slices.DeleteFunc(kv, func(p [2]string) bool { return p[0] == "cpu" })
	}
	return kv
}
