package testfw

import (
	crand "crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Environment variables read by the framework.
const (
	envSeed        = "GOGRAPH_TEST_SEED"
	envMultiplier  = "GOGRAPH_TEST_MULTIPLIER"
	envIters       = "GOGRAPH_TEST_ITERS"
	envVerbose     = "GOGRAPH_TEST_VERBOSE"
	envMaxFailures = "GOGRAPH_TEST_MAXFAILURES"
	envLeaveTemp   = "GOGRAPH_TEST_LEAVE_TEMP"
	envPin         = "GOGRAPH_TEST_PIN"
	envAwaitsFix   = "GOGRAPH_TEST_AWAITSFIX"
	envMonster     = "GOGRAPH_TEST_MONSTER"
)

// Config is the framework configuration of one test process, parsed once
// from the environment. It is a plain value: copies are independent and safe
// to read concurrently.
type Config struct {
	// Master is the master seed: MASTER of GOGRAPH_TEST_SEED, or 8 bytes of
	// crypto/rand when the variable is unset.
	Master uint64
	// MasterFromEnv reports whether Master came from GOGRAPH_TEST_SEED.
	MasterFromEnv bool
	// Sub is the pinned test seed (SUB of GOGRAPH_TEST_SEED=MASTER:SUB);
	// meaningful only when SubPinned is true.
	Sub uint64
	// SubPinned reports whether GOGRAPH_TEST_SEED carried a SUB part, which
	// pins every test seed to Sub.
	SubPinned bool
	// Multiplier scales test intensity (GOGRAPH_TEST_MULTIPLIER, at least 1;
	// default 1 short, 2 soak, 4 nightly).
	Multiplier int
	// Iters is the number of iterations [Iterate] runs (GOGRAPH_TEST_ITERS,
	// at least 1, default 1).
	Iters int
	// Verbose enables [Env.Logf] (GOGRAPH_TEST_VERBOSE=1).
	Verbose bool
	// MaxFailures is the failure budget (GOGRAPH_TEST_MAXFAILURES); 0 means
	// unlimited.
	MaxFailures int
	// LeaveTemp keeps [Env.TempDir] directories of passing tests
	// (GOGRAPH_TEST_LEAVE_TEMP=1).
	LeaveTemp bool
	// Pin is the raw GOGRAPH_TEST_PIN value, interpreted by the engine
	// configuration layer.
	Pin string
	// AwaitsFix runs tests gated by [AwaitsFix] (GOGRAPH_TEST_AWAITSFIX=1).
	AwaitsFix bool
	// Monster runs tests gated by [RequireMonster] (GOGRAPH_TEST_MONSTER=1).
	Monster bool
}

// loadConfig parses the process configuration exactly once. It is the only
// package-level state besides the failure counter; the result is immutable.
var loadConfig = sync.OnceValues(parseConfig)

// parseConfig reads every GOGRAPH_TEST_* variable. Any unparsable value is an
// error naming the variable: the framework fails closed rather than default.
func parseConfig() (*Config, error) {
	c := &Config{Iters: 1}
	var err error

	if v := os.Getenv(envSeed); v != "" {
		master, sub, pinned := strings.Cut(v, ":")
		if c.Master, err = parseHex(envSeed, master); err != nil {
			return nil, err
		}
		if pinned {
			if c.Sub, err = parseHex(envSeed, sub); err != nil {
				return nil, err
			}
			c.SubPinned = true
		}
		c.MasterFromEnv = true
	} else {
		var b [8]byte
		if _, err := crand.Read(b[:]); err != nil {
			return nil, fmt.Errorf("draw master seed: %w", err)
		}
		c.Master = binary.LittleEndian.Uint64(b[:])
	}

	c.Multiplier = defaultMultiplier(Layer())
	if v := os.Getenv(envMultiplier); v != "" {
		if c.Multiplier, err = parsePositive(envMultiplier, v, 1); err != nil {
			return nil, err
		}
	}
	if v := os.Getenv(envIters); v != "" {
		if c.Iters, err = parsePositive(envIters, v, 1); err != nil {
			return nil, err
		}
	}
	if v := os.Getenv(envMaxFailures); v != "" {
		if c.MaxFailures, err = parsePositive(envMaxFailures, v, 0); err != nil {
			return nil, err
		}
	}
	for _, b := range []struct {
		name string
		dst  *bool
	}{
		{envVerbose, &c.Verbose},
		{envLeaveTemp, &c.LeaveTemp},
		{envAwaitsFix, &c.AwaitsFix},
		{envMonster, &c.Monster},
	} {
		if *b.dst, err = parseFlag(b.name, os.Getenv(b.name)); err != nil {
			return nil, err
		}
	}
	c.Pin = os.Getenv(envPin)
	return c, nil
}

// parseHex parses a 64-bit hexadecimal seed without a 0x prefix.
func parseHex(name, v string) (uint64, error) {
	n, err := strconv.ParseUint(v, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: want hexadecimal MASTER or MASTER:SUB (at most 16 digits each): %w", name, os.Getenv(name), err)
	}
	return n, nil
}

// parsePositive parses a decimal integer of at least lowest.
func parsePositive(name, v string, lowest int) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: want an integer >= %d: %w", name, v, lowest, err)
	}
	if n < lowest {
		return 0, fmt.Errorf("invalid %s=%q: want an integer >= %d", name, v, lowest)
	}
	return n, nil
}

// parseFlag parses an optional 0/1 switch; unset or empty means 0.
func parseFlag(name, v string) (bool, error) {
	switch v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("invalid %s=%q: want 0 or 1", name, v)
	}
}

// currentConfig returns the parsed configuration or panics. It serves the
// package-level helpers, which have no test to fail; they are reachable with
// an invalid configuration only when neither [Main] nor [Begin] ran first,
// both of which refuse an invalid configuration.
func currentConfig() *Config {
	c, err := loadConfig()
	if err != nil {
		panic("testfw: " + err.Error())
	}
	return c
}
