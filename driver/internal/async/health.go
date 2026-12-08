package async

import (
	"context"
	"sync/atomic"
	"time"
)

// healthLoop runs in a background goroutine for pools that configure a
// positive HealthCheck interval. On each tick it iterates every worker's
// idle list, evicts expired/broken connections, and pings the remaining
// ones with a short timeout.
func (p *Pool[C]) healthLoop() {
	defer close(p.hcDone)
	ticker := time.NewTicker(p.cfg.HealthCheck)
	defer ticker.Stop()
	for {
		select {
		case <-p.hcStop:
			return
		case now := <-ticker.C:
			p.healthSweep(now)
		}
	}
}

// healthSweep does one pass over every worker's idle list. Conns that are
// expired, idle-too-long, or fail Ping are closed and removed from the
// pool. Per-worker locks are held only while mutating the idle slice.
//
// It takes one connection off a list at a time, the least recently used
// first, and is done with it (back on the list, or closed and no longer
// counted) before it takes the next. When the pool has MaxOpen, the
// connection it holds holds a semaphore slot, as an acquired connection does,
// so that a caller at MaxOpen counts it as in use and finds another
// connection or room to dial (maxopen.go); the slot is freed as soon as that
// connection is done, so such a caller waits for at most one Ping (bounded
// by pingTimeout), never for the rest of the list. With no slot free, the
// rest of the list waits for the next sweep.
//
// The snapshot and survivors slices hold one connection each. They keep the
// generic operations of the sweep, and so the entries of the dictionary that
// Pool's methods share, as they were: taking one out changes the offsets
// Acquire and Release load (see ceiling.go and releaseSlot).
func (p *Pool[C]) healthSweep(now time.Time) {
	for _, slot := range p.perWorker {
		slot.mu.Lock()
		n := len(slot.idle)
		slot.mu.Unlock()
		for ; n > 0; n-- {
			slot.mu.Lock()
			if len(slot.idle) == 0 {
				slot.mu.Unlock()
				break
			}
			k := 1
			if p.sem != nil {
				select {
				case p.sem <- struct{}{}:
				default:
					k = 0
				}
				if k == 0 {
					slot.mu.Unlock()
					break
				}
			}
			// Snapshot and clear; inspect outside the lock so Ping does not
			// block Acquire.
			snapshot := make([]C, k)
			copy(snapshot, slot.idle)
			var zero C
			rest := len(slot.idle) - k
			for i := 0; i < rest; i++ {
				slot.idle[i] = slot.idle[k+i]
			}
			for i := rest; i < len(slot.idle); i++ {
				slot.idle[i] = zero
			}
			slot.idle = slot.idle[:rest]
			slot.mu.Unlock()

			var survivors []C
			for _, c := range snapshot {
				if c.IsExpired(now) || c.IsIdleTooLong(now) {
					_ = c.Close()
					atomic.AddInt64(&p.openCount, -1)
					releaseSlot(p.sem)
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), pingTimeout(p.cfg.HealthCheck))
				err := c.Ping(ctx)
				cancel()
				if err != nil {
					_ = c.Close()
					atomic.AddInt64(&p.openCount, -1)
					releaseSlot(p.sem)
					continue
				}
				survivors = append(survivors, c)
			}

			// Reinsert the survivor, honoring MaxIdlePerWorker.
			slot.mu.Lock()
			for _, c := range survivors {
				if p.cfg.MaxIdlePerWorker > 0 && len(slot.idle) >= p.cfg.MaxIdlePerWorker {
					slot.mu.Unlock()
					_ = c.Close()
					atomic.AddInt64(&p.openCount, -1)
					slot.mu.Lock()
					continue
				}
				slot.idle = append(slot.idle, c)
			}
			slot.mu.Unlock()
			for range survivors {
				releaseSlot(p.sem)
			}
		}
	}
}

// releaseSlot frees the semaphore slot of a connection the sweep held. It is
// a plain function, not p.releaseSem: a call from healthSweep to another
// method of Pool adds an entry to the dictionary that Pool's methods share,
// ahead of the ones Acquire loads (see ceiling.go).
func releaseSlot(sem chan struct{}) {
	if sem != nil {
		<-sem
	}
}

// pingTimeout derives a per-ping timeout from the health-check interval.
// We never wait longer than the interval itself to keep the sweep bounded.
func pingTimeout(interval time.Duration) time.Duration {
	if interval <= 0 {
		return time.Second
	}
	if interval > 5*time.Second {
		return 5 * time.Second
	}
	return interval
}
