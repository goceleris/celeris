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
// When the pool has MaxOpen, each connection the sweep takes off a list
// holds a semaphore slot until it is back on the list or closed, as an
// acquired connection does, so that a caller at MaxOpen counts it as in use
// and finds another connection or room to dial (maxopen.go). The sweep takes
// as many connections as there are free slots, the least recently used
// first, and leaves the rest of the list for the next sweep.
func (p *Pool[C]) healthSweep(now time.Time) {
	for _, slot := range p.perWorker {
		slot.mu.Lock()
		if len(slot.idle) == 0 {
			slot.mu.Unlock()
			continue
		}
		k := len(slot.idle)
		if p.sem != nil {
			k = 0
		slots:
			for k < len(slot.idle) {
				select {
				case p.sem <- struct{}{}:
					k++
				default:
					break slots
				}
			}
			if k == 0 {
				slot.mu.Unlock()
				continue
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

		// Reinsert survivors, honoring MaxIdlePerWorker.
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
