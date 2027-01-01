package snapstream

// snapstream_test.go — the registration route (rmp #3463, tested by
// rmp #3500): an opener must be registered before Open, is registered once,
// and receives the caller's filesystem and directory unchanged. The readers
// themselves are tested in store/snapshot, which implements them.
//
// Layer: short.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestRegisterAndOpen is not parallel: it replaces the package registration,
// which is written once during initialisation in production.
func TestRegisterAndOpen(t *testing.T) {
	saved := open
	t.Cleanup(func() { open = saved })
	open = nil

	mustPanic := func(name, want string, f func()) {
		t.Helper()
		defer func() {
			r := recover()
			if s, ok := r.(string); !ok || !strings.Contains(s, want) {
				t.Errorf("%s: recovered %v, want a panic containing %q", name, r, want)
			}
		}()
		f()
	}
	mustPanic("Open unregistered", "has not registered", func() { _, _ = Open("d") })
	mustPanic("OpenFS unregistered", "has not registered", func() { _, _ = OpenFS(nil, "d") })

	errSentinel := errors.New("sentinel")
	var gotFS any
	var gotDir string
	Register(func(_ context.Context, fsys any, dir string) (Source, error) {
		gotFS, gotDir = fsys, dir
		return nil, errSentinel
	})

	tests := []struct {
		name    string
		call    func() (Source, error)
		wantFS  any
		wantDir string
	}{
		{"Open passes the OS backend as nil", func() (Source, error) { return Open("a/b") }, nil, "a/b"},
		{"OpenFS passes fsys through", func() (Source, error) { return OpenFS(42, "c") }, 42, "c"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, err := tc.call()
			if src != nil || !errors.Is(err, errSentinel) {
				t.Errorf("got %v, %v; want the opener's result", src, err)
			}
			if gotFS != tc.wantFS || gotDir != tc.wantDir {
				t.Errorf("opener received (%v, %q), want (%v, %q)", gotFS, gotDir, tc.wantFS, tc.wantDir)
			}
		})
	}

	mustPanic("second Register", "called twice", func() {
		Register(func(context.Context, any, string) (Source, error) { return nil, nil })
	})
}
