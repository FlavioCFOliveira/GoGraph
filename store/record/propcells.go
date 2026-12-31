package record

import (
	"encoding/binary"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
)

func init() { readseam.Register(readseam.PropWalk, walkProps) }

// walkProps goes on with the pass of c over block until key upto of c.Keys is decided. It reads
// of block what [FindProp] would read for that key, and reports the same damage, but does not
// begin again: the calls for one block together read it once. After an error c is as it was at the
// damage, so the next call reports it again. block is shorter than 4 GiB.
func walkProps(block []byte, c *readseam.PropCells, upto int) error {
	for int(c.Done) <= upto {
		if int(c.Off) >= len(block) {
			for ; int(c.Done) < len(c.Keys); c.Done++ {
				c.At[c.Done] = 0
			}
			return nil
		}
		k, n := binary.Uvarint(block[c.Off:])
		switch {
		case n <= 0 || k > math.MaxUint32:
			return corrupt("malformed property key")
		case c.Off > 0 && k <= uint64(c.Prev):
			return corrupt("property keys out of order")
		}
		for int(c.Done) < len(c.Keys) && uint64(c.Keys[c.Done]) < k {
			c.At[c.Done] = 0
			c.Done++
		}
		if int(c.Done) < len(c.Keys) && uint64(c.Keys[c.Done]) == k {
			c.At[c.Done] = c.Off + 1
			c.Done++
		}
		if int(c.Done) > upto {
			return nil // the entry at Off is passed over when a later key is asked for
		}
		l, err := skipValue(block[int(c.Off)+n:])
		if err != nil {
			return err
		}
		c.Off, c.Prev = c.Off+uint32(n+l), uint32(k) //nolint:gosec // G115: within the block, which its giver bounds to 32 bits
	}
	return nil
}
