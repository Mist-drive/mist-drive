package quota

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestDiskGuard(t *testing.T) {
	const gib = int64(1) << 30
	var g DiskGuard
	free := func() int64 { return 10*gib + diskMargin }

	// Parallel copies can't all claim the same free space.
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if g.TryReserve(free, 2*gib) {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 5 {
		t.Fatalf("reserved %d copies of 2 GiB in 10 GiB, want 5", ok.Load())
	}

	g.Release(2 * gib)
	if g.TryReserve(free, 2*gib+1) {
		t.Fatal("must not eat into the margin")
	}
	if !g.TryReserve(free, 2*gib) {
		t.Fatal("released space must be usable again")
	}
	if !g.TryReserve(func() int64 { return 0 }, gib) {
		t.Fatal("unknown free space must not block")
	}
}
