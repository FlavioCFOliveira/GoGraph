package engcfg

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Pin keys of GOGRAPH_TEST_PIN (package documentation).
const (
	pinPageCache         = "pagecache"
	pinMemBudget         = "membudget"
	pinEvictReserve      = "evictreserve"
	pinWBWorkers         = "wbworkers"
	pinPFWorkers         = "pfworkers"
	pinPFQueue           = "pfqueue"
	pinStreams           = "streams"
	pinCkptWAL           = "ckptwal"
	pinCkptInterval      = "ckptinterval"
	pinCkptRate          = "ckptrate"
	pinWALBuf            = "walbuf"
	pinUndoRetention     = "undoretention"
	pinPurgeTxs          = "purgetxs"
	pinPurgeRecords      = "purgerecords"
	pinIOMode            = "iomode"
	pinWeightCopy        = "weightcopy"
	pinGOMAXPROCS        = "gomaxprocs"
	pinFS                = "fs"
	pinPlanCache         = "plancache"
	pinParallelThreshold = "parallelthreshold"
	pinTogglePrefix      = "toggle."
)

// pinKind is the value syntax of a pin key.
type pinKind uint8

const (
	kindSize       pinKind = iota // signed bytes, optional KiB/MiB suffix
	kindInt                       // signed decimal integer
	kindNonNeg                    // decimal integer >= 0
	kindPositive                  // decimal integer >= 1
	kindDuration                  // time.ParseDuration
	kindIOMode                    // default|buffered|nocache|directio
	kindWeightCopy                // default|on|off
	kindName                      // any non-empty string
	kindOnOff                     // on|off
)

// pinKindOf returns the value syntax of a pin key; toggle.<Field> keys are
// checked against the planner toggles of cypher.EngineOptions.
func pinKindOf(key string) (pinKind, bool) {
	if field, ok := strings.CutPrefix(key, pinTogglePrefix); ok {
		return kindOnOff, toggleIndex(field) >= 0
	}
	switch key {
	case pinPageCache, pinMemBudget, pinCkptWAL, pinCkptRate, pinWALBuf, pinUndoRetention:
		return kindSize, true
	case pinEvictReserve, pinWBWorkers, pinPFWorkers, pinPFQueue, pinStreams, pinPurgeTxs, pinPurgeRecords:
		return kindInt, true
	case pinCkptInterval:
		return kindDuration, true
	case pinIOMode:
		return kindIOMode, true
	case pinWeightCopy:
		return kindWeightCopy, true
	case pinGOMAXPROCS:
		return kindPositive, true
	case pinFS:
		return kindName, true
	case pinPlanCache, pinParallelThreshold:
		return kindNonNeg, true
	}
	return 0, false
}

// errPin is wrapped by every pin parse error.
var errPin = errors.New("invalid GOGRAPH_TEST_PIN")

// pin is one parsed key=value pair.
type pin struct {
	raw  string            // the pair as written, "key=value", for messages
	num  int64             // the value of the size, integer, duration and on/off kinds
	str  string            // the value of kindName
	mode *pagefile.IOMode  // the value of kindIOMode; nil for default
	wc   record.WeightCopy // the value of kindWeightCopy
}

// pinSet is the parsed GOGRAPH_TEST_PIN. The zero value pins nothing.
type pinSet struct {
	m map[string]pin
}

// get returns the pin of key.
func (p pinSet) get(key string) (pin, bool) {
	v, ok := p.m[key]
	return v, ok
}

// parsePins parses a comma-separated key=value list; the empty string pins
// nothing. A malformed pair, an unknown or repeated key, or a value that
// does not parse is an error wrapping errPin.
func parsePins(s string) (pinSet, error) {
	var ps pinSet
	if strings.TrimSpace(s) == "" {
		return ps, nil
	}
	ps.m = make(map[string]pin)
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		key, val, ok := strings.Cut(item, "=")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if !ok || key == "" || val == "" {
			return pinSet{}, fmt.Errorf("%w: %q is not key=value", errPin, item)
		}
		if _, dup := ps.m[key]; dup {
			return pinSet{}, fmt.Errorf("%w: key %q given twice", errPin, key)
		}
		kind, known := pinKindOf(key)
		if !known {
			return pinSet{}, fmt.Errorf("%w: unknown key %q", errPin, key)
		}
		p, err := parsePinValue(kind, val)
		if err != nil {
			return pinSet{}, fmt.Errorf("%w: %s=%s: %w", errPin, key, val, err)
		}
		p.raw = key + "=" + val
		ps.m[key] = p
	}
	return ps, nil
}

// parsePinValue parses val as kind.
func parsePinValue(kind pinKind, val string) (pin, error) {
	switch kind {
	case kindSize:
		n, err := parseSize(val)
		return pin{num: n}, err
	case kindInt, kindNonNeg, kindPositive:
		n, err := strconv.ParseInt(val, 10, 0)
		switch {
		case err != nil:
			return pin{}, err
		case kind == kindNonNeg && n < 0:
			return pin{}, errors.New("want an integer >= 0")
		case kind == kindPositive && n < 1:
			return pin{}, errors.New("want an integer >= 1")
		}
		return pin{num: n}, nil
	case kindDuration:
		d, err := time.ParseDuration(val)
		return pin{num: int64(d)}, err
	case kindIOMode:
		switch strings.ToLower(val) {
		case "default":
			return pin{}, nil
		case "buffered":
			return pin{mode: ioMode(pagefile.Buffered)}, nil
		case "nocache":
			return pin{mode: ioMode(pagefile.NoCache)}, nil
		case "directio":
			return pin{mode: ioMode(pagefile.DirectIO)}, nil
		}
		return pin{}, errors.New("want default, buffered, nocache or directio")
	case kindWeightCopy:
		switch strings.ToLower(val) {
		case "default":
			return pin{wc: record.WeightCopyDefault}, nil
		case "on":
			return pin{wc: record.WeightCopyOn}, nil
		case "off":
			return pin{wc: record.WeightCopyOff}, nil
		}
		return pin{}, errors.New("want default, on or off")
	case kindOnOff:
		switch strings.ToLower(val) {
		case "on":
			return pin{num: 1}, nil
		case "off":
			return pin{num: 0}, nil
		}
		return pin{}, errors.New("want on or off")
	default: // kindName
		return pin{str: val}, nil
	}
}

// parseSize parses a signed decimal byte count with an optional KiB or MiB
// suffix, refusing a value that overflows int64.
func parseSize(s string) (int64, error) {
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "MiB"):
		mult, s = 1<<20, strings.TrimSuffix(s, "MiB")
	case strings.HasSuffix(s, "KiB"):
		mult, s = 1<<10, strings.TrimSuffix(s, "KiB")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("want bytes with an optional KiB or MiB suffix: %w", err)
	}
	if n > math.MaxInt64/mult || n < math.MinInt64/mult {
		return 0, errors.New("size overflows int64")
	}
	return n * mult, nil
}

// formatSize renders n as parseSize reads it, with the largest exact suffix.
func formatSize(n int64) string {
	switch {
	case n != 0 && n%(1<<20) == 0:
		return strconv.FormatInt(n/(1<<20), 10) + "MiB"
	case n != 0 && n%(1<<10) == 0:
		return strconv.FormatInt(n/(1<<10), 10) + "KiB"
	}
	return strconv.FormatInt(n, 10)
}
