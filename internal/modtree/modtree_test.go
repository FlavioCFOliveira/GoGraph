package modtree

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsNestedModule(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	nested := filepath.Join(root, "tools", "nested")
	plain := filepath.Join(root, "pkg")
	for _, d := range []string{nested, plain} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{root, nested} {
		if err := os.WriteFile(filepath.Join(d, "go.mod"), []byte("module m\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name string
		dir  string
		want bool
	}{
		{"the module root itself", root, false},
		{"the module root, unclean", root + string(filepath.Separator), false},
		{"a directory holding its own go.mod", nested, true},
		{"the nested module's parent", filepath.Dir(nested), false},
		{"a plain package directory", plain, false},
		{"a directory that does not exist", filepath.Join(root, "absent"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsNestedModule(root, tc.dir); got != tc.want {
				t.Errorf("IsNestedModule(root, %q) = %t, want %t", tc.dir, got, tc.want)
			}
		})
	}
}
