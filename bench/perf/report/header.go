package report

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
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
// and storage. Status, Error and the fixtures are completed at close.
//
// A Header is plain data: safe for concurrent reads, not for concurrent
// mutation.
type Header struct {
	Script       string          `json:"script"`
	ScriptSHA256 string          `json:"script_sha256"`
	Tree         string          `json:"tree"`
	Properties   []perf.Property `json:"properties"`
	Commit       string          `json:"commit"`
	Dirty        bool            `json:"dirty"`
	GoVersion    string          `json:"go_version"`
	GOOS         string          `json:"goos"`
	GOARCH       string          `json:"goarch"`
	GOMAXPROCS   int             `json:"gomaxprocs"`
	NumCPU       int             `json:"num_cpu"`
	CoreClasses  CoreClasses     `json:"core_classes"`
	GOGC         string          `json:"gogc"`
	GOMEMLIMIT   int64           `json:"gomemlimit"`
	DataDir      Mount           `json:"data_dir"`
	OutDir       Mount           `json:"out_dir"`
	FsyncLatency string          `json:"fsync_latency"`
	Fixtures     map[string]any  `json:"fixtures"`
	Annotations  map[string]any  `json:"annotations"`
	LoadAvg      []float64       `json:"load_avg"`
	Started      time.Time       `json:"started"`
	Status       string          `json:"status"`
	Error        string          `json:"error,omitempty"`
}

// HeaderKeys lists every JSON key of a header, in order.
var HeaderKeys = []string{
	"script", "script_sha256", "tree", "properties", "commit", "dirty", "go_version", "goos", "goarch",
	"gomaxprocs", "num_cpu", "core_classes", "gogc", "gomemlimit", "data_dir", "out_dir", "fsync_latency",
	"fixtures", "annotations", "load_avg", "started", "status",
}

func collectHeader(opts *Options, tree, sum string) Header {
	h := Header{
		Script:       opts.Plan.Name(),
		ScriptSHA256: sum,
		Tree:         tree,
		Properties:   opts.Plan.Properties(),
		Commit:       "unknown",
		GoVersion:    runtime.Version(),
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		GOMAXPROCS:   runtime.GOMAXPROCS(0),
		NumCPU:       runtime.NumCPU(),
		CoreClasses:  coreClasses(),
		GOGC:         os.Getenv("GOGC"),
		GOMEMLIMIT:   debug.SetMemoryLimit(-1),
		DataDir:      StatMount(opts.DataDir),
		OutDir:       StatMount(opts.Dir),
		FsyncLatency: "not declared",
		Fixtures:     map[string]any{},
		Annotations:  map[string]any{},
		LoadAvg:      loadAvg(),
		Started:      time.Now().UTC(),
		Status:       "running",
	}
	if h.GOGC == "" {
		h.GOGC = "100 (default)"
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				h.Commit = s.Value
			case "vcs.modified":
				h.Dirty = s.Value == "true"
			}
		}
	}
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
	w("commit", h.Commit+map[bool]string{true: " (dirty)", false: ""}[h.Dirty])
	w("go", h.GoVersion+" "+h.GOOS+"/"+h.GOARCH)
	w("cpus", fmt.Sprintf("GOMAXPROCS=%d NumCPU=%d perf=%d eff=%d", h.GOMAXPROCS, h.NumCPU, h.CoreClasses.Performance, h.CoreClasses.Efficiency))
	w("memory", fmt.Sprintf("GOGC=%s GOMEMLIMIT=%d", h.GOGC, h.GOMEMLIMIT))
	w("data dir", fmt.Sprintf("%s (%s %s)", h.DataDir.Path, h.DataDir.MountPoint, h.DataDir.FSType))
	w("out dir", fmt.Sprintf("%s (%s %s)", h.OutDir.Path, h.OutDir.MountPoint, h.OutDir.FSType))
	w("fsync", h.FsyncLatency)
	w("load avg", h.LoadAvg)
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
// requires.
func (h *Header) benchConfig() [][2]string {
	return [][2]string{
		{"goos", h.GOOS}, {"goarch", h.GOARCH}, {"pkg", "github.com/FlavioCFOliveira/GoGraph/bench/perf"},
		{"script", h.Script}, {"script-sha256", h.ScriptSHA256}, {"commit", h.Commit},
		{"dirty", strconv.FormatBool(h.Dirty)}, {"go", h.GoVersion},
		{"gomaxprocs", strconv.Itoa(h.GOMAXPROCS)}, {"numcpu", strconv.Itoa(h.NumCPU)},
		{"gogc", h.GOGC}, {"gomemlimit", strconv.FormatInt(h.GOMEMLIMIT, 10)}, {"fsync", h.FsyncLatency},
	}
}
