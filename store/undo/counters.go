package undo

import "sync/atomic"

// counters.go — what the writers count for [Store.Stats] (rmp #4226).
//
// Each transaction counts its records, its bytes, itself and its commit. In words that all
// writers share, each of these moves a cache line from core to core, for a total that somebody
// reads now and then. So the counts are striped, as mvcc.WriteCounters are: a transaction counts
// in the bank of its undo stream. A stream has one holder at a time, and transactions that run at the
// same time hold streams that differ modulo 64 (mvcc.CommitStatus, rmp #4181), so a bank has one
// writer nearly always.
//
// A total is the sum of the banks. It is exact when no transaction is running.

// txCounterBanks is the number of banks, a power of two.
const txCounterBanks = 64

// txCounterBank is one bank, alone on its cache lines: 128 bytes, the size of a prefetched pair.
// Its counters share it on purpose, since one transaction writes them all.
type txCounterBank struct {
	records      atomic.Uint64
	bytes        atomic.Uint64
	transactions atomic.Uint64
	commits      atomic.Uint64
	overwrites   atomic.Uint64
	_            [128 - 5*8]byte
}

// txCounters are the banks. The zero value is ready to use, by any number of goroutines.
type txCounters struct {
	banks [txCounterBanks]txCounterBank
}

// of returns the bank of the transactions of an undo stream.
func (c *txCounters) of(stream uint16) *txCounterBank { return &c.banks[stream%txCounterBanks] }

// appended counts one undo record of n bytes.
func (b *txCounterBank) appended(n int) {
	b.records.Add(1)
	b.bytes.Add(uint64(n)) //nolint:gosec // G115: a record has a size above 0.
}

// addTo adds the totals to s.
func (c *txCounters) addTo(s *Stats) {
	for i := range c.banks {
		b := &c.banks[i]
		s.Records += b.records.Load()
		s.Bytes += b.bytes.Load()
		s.Transactions += b.transactions.Load()
		s.Commits += b.commits.Load()
		s.Overwrites += b.overwrites.Load()
	}
}
