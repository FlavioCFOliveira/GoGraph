// Command emitcorpus writes the input graphs of the algorithm goldens, one file
// per family, from the manifest of package golden. Run it from the module root
// after changing the manifest or an oracle generator, then run
// gen/nx_goldens.py.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
)

func main() {
	family := flag.String("family", "", "family to write; empty writes every family")
	out := flag.String("out", "internal/testfw/golden/testdata/corpus", "output directory")
	flag.Parse()
	if err := run(*family, *out); err != nil {
		fmt.Fprintln(os.Stderr, "emitcorpus:", err)
		os.Exit(1)
	}
}

func run(family, out string) error {
	m, err := golden.ReadManifest()
	if err != nil {
		return err
	}
	list := golden.Families()
	if family != "" {
		list = []string{family}
	}
	for _, f := range list {
		c, err := m.GenerateFamily(f)
		if err != nil {
			return err
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(c); err != nil {
			return fmt.Errorf("family %s: %w", f, err)
		}
		if err := os.WriteFile(filepath.Join(out, f+".json"), b.Bytes(), 0o600); err != nil {
			return err
		}
	}
	return nil
}
