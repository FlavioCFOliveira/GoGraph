package lpg_test

import (
	"fmt"
	"log"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// ExampleWriteView_AddNodeWith creates whole nodes in one transaction.
func ExampleWriteView_AddNodeWith() {
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			log.Print(err)
		}
	}()

	err = g.ApplyVersioned(func(tx lpg.WriteTx) error {
		w := g.Writer(tx)
		for i, name := range []string{"alice", "bob", "alice"} {
			created, err := w.AddNodeWith(name, []string{"Person"}, []lpg.Property{
				{Key: "name", Value: lpg.StringValue(name)},
				{Key: "row", Value: lpg.Int64Value(int64(i))},
			})
			if err != nil {
				return err
			}
			fmt.Println(name, created)
		}
		return nil
	})
	if err != nil {
		log.Print(err)
		return
	}
	row, _ := g.GetNodeProperty("alice", "row")
	n, _ := row.Int64()
	fmt.Println(g.NodeLabels("alice"), n)
	// Output:
	// alice true
	// bob true
	// alice false
	// [Person] 0
}
