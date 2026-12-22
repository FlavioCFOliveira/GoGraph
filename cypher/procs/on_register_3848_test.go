package procs_test

// on_register_3848_test.go — rmp #3848: Registry.OnRegister.
//
// Layer: short.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestOnRegister_3848(t *testing.T) {
	testfw.Begin(t)
	reg := procs.NewRegistry()
	sig := procs.Signature{Namespace: []string{"p"}, Name: "q"}
	calls := 0
	for range 2 {
		reg.OnRegister(func() {
			if _, err := reg.Lookup(sig.Namespace, sig.Name); err != nil {
				t.Errorf("called before the procedure can be looked up: %v", err)
			}
			calls++
		})
	}
	if err := reg.Register(sig, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("%d calls, want 2", calls)
	}
	if err := reg.Register(sig, nil); !errors.Is(err, procs.ErrProcAlreadyExists) {
		t.Fatalf("a second registration: %v", err)
	}
	if calls != 2 {
		t.Errorf("a refused registration called the functions")
	}
}
