package quota

import "sync"

// diskMargin stays free for everything else writing to the disk (SQLite,
// logs, uploads). Small, so a nearly full server can still trash small files.
const diskMargin = 256 << 20

// DiskGuard tracks the bytes being copied server-wide, so parallel copies
// can't all count on the same free space. Zero value is ready to use.
// ponytail: uploads only check free space, they don't reserve here.
type DiskGuard struct {
	mu       sync.Mutex
	inFlight int64
}

// TryReserve books size bytes if they fit next to the copies already running.
// free is read under the lock: an older value could miss a copy that just
// finished and released its bytes. free() <= 0 means unknown, always allowed.
// A half-written copy counts twice, which errs on the safe side.
func (g *DiskGuard) TryReserve(free func() int64, size int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := free(); f > 0 && f-g.inFlight-size < diskMargin {
		return false
	}
	g.inFlight += size
	return true
}

// Release gives back bytes booked by a successful TryReserve.
func (g *DiskGuard) Release(size int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inFlight -= size
}
