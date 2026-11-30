package packstream

import "testing"

// BenchmarkInboundBudget_ReserveRelease measures one reservation and its
// release on an enabled budget — the pair the Bolt reassembly reader issues per
// inbound chunk. It is the cost the utilisation gauge (rmp #2201) must not
// perturb; compare runs with benchstat.
func BenchmarkInboundBudget_ReserveRelease(b *testing.B) {
	bud := NewInboundBudget(1 << 30)
	b.ReportAllocs()
	for b.Loop() {
		if !bud.TryReserve(64 << 10) {
			b.Fatal("reserve refused")
		}
		bud.Release(64 << 10)
	}
}
