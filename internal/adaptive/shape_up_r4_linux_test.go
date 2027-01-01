//go:build linux

package adaptive

import (
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// R4 (v1.6.0 retune): the epoll to io_uring up point depends on the shape of
// the load, read from one telemetry snapshot. Production values: 12 conns per
// loop for a small-payload workload above 1000 requests/s, 1.9 for a post-4k
// class (at least 2 KiB read per request), 2 for a churn class (under 2
// requests per accepted connection), 24 below the request-rate floor, 48 for
// the fast path, and the 8 KiB read+written limit checked first. The tests
// drive evaluate with a synthetic snapshot, so the field read is the one
// production fills (liveSampler.Sample).

// shapeSnap is a snapshot of a small-payload request/response load.
func shapeSnap(cpw float64) TelemetrySnapshot {
	return TelemetrySnapshot{
		ConnsPerWorker:  cpw,
		ThroughputRPS:   20000,
		AcceptRate:      10, // keep-alive: a handful of accepts a second
		BytesPerReq:     250,
		BytesReadPerReq: 120,
	}
}

// shapeTick returns the 1-based tick of the first switch recommendation of an
// epoll-active controller held at snap, 0 for none within maxTicks. shapes
// says whether the R4 table is on (production) or off (newController default).
func shapeTick(snap TelemetrySnapshot, shapes bool, maxTicks int) int {
	epoll, iou := newMockEngine(engine.Epoll), newMockEngine(engine.IOUring)
	samp := newSyntheticSampler()
	samp.Set(engine.Epoll, snap)
	c := newController(epoll, iou, samp, testLogger())
	c.cooldown = 0
	if shapes {
		c.enableShapeUpPoints()
	}
	t0 := time.Now()
	for i := 0; i < maxTicks; i++ {
		if c.evaluate(t0.Add(time.Duration(i)*time.Second), false) {
			return i + 1
		}
	}
	return 0
}

func TestShapeUpPointsR4(t *testing.T) {
	with := func(s TelemetrySnapshot, f func(*TelemetrySnapshot)) TelemetrySnapshot { f(&s); return s }
	post4k := func(cpw float64) TelemetrySnapshot {
		s := shapeSnap(cpw)
		s.BytesReadPerReq, s.BytesPerReq = 4200, 4350
		return s
	}
	churn := func(cpw float64) TelemetrySnapshot {
		s := shapeSnap(cpw)
		s.AcceptRate = 15000 // 1.33 requests per accepted connection
		return s
	}
	for _, tc := range []struct {
		name string
		snap TelemetrySnapshot
		want int // tick of the first recommendation, 0 = never
	}{
		// the generic point: 12, two ticks, the fast path 48 on one tick
		{"generic just under 12", shapeSnap(11.9), 0},
		{"generic at 12 sustained two ticks", shapeSnap(12), 2},
		{"generic under the fast path", shapeSnap(47.9), 2},
		{"generic at the fast path", shapeSnap(48), 1},
		// the request-rate floor: under 1000 rps the old 24 and 48 stand, unconditionally
		{"under the floor at 12 (idle keep-alive pool)", with(shapeSnap(12), func(s *TelemetrySnapshot) { s.ThroughputRPS = 999 }), 0},
		{"under the floor at 23.9", with(shapeSnap(23.9), func(s *TelemetrySnapshot) { s.ThroughputRPS = 999 }), 0},
		{"under the floor at 24", with(shapeSnap(24), func(s *TelemetrySnapshot) { s.ThroughputRPS = 999 }), 2},
		{"under the floor at 48 (fast path)", with(shapeSnap(48), func(s *TelemetrySnapshot) { s.ThroughputRPS = 0 }), 1},
		{"at the floor, 1000 rps", with(shapeSnap(12), func(s *TelemetrySnapshot) { s.ThroughputRPS = 1000 }), 2},
		// post-4k: at least 2 KiB read per request, point 1.9
		{"post-4k just under 1.9", post4k(1.89), 0},
		{"post-4k at 1.9", post4k(1.9), 2},
		{"post-4k at 2", post4k(2), 2},
		{"post-4k at 2 under the floor", with(post4k(2), func(s *TelemetrySnapshot) { s.ThroughputRPS = 999 }), 0},
		{"post-4k lower edge: 2048 read per request", with(post4k(1.9), func(s *TelemetrySnapshot) { s.BytesReadPerReq = 2048 }), 2},
		{"just under the post-4k lower edge: generic", with(post4k(2), func(s *TelemetrySnapshot) { s.BytesReadPerReq, s.BytesPerReq = 2047, 2300 }), 0},
		{"a 4 KiB RESPONSE is not post-4k (small read, large written)", with(shapeSnap(2), func(s *TelemetrySnapshot) { s.BytesPerReq = 4300 }), 0},
		{"a 4 KiB response at the generic point", with(shapeSnap(12), func(s *TelemetrySnapshot) { s.BytesPerReq = 4300 }), 2},
		// the 8 KiB read+written limit is checked first and is unchanged
		{"8 KiB limit beats the post-4k class", with(post4k(60), func(s *TelemetrySnapshot) { s.BytesPerReq = 8192 }), 0},
		{"8 KiB limit beats the generic class", with(shapeSnap(60), func(s *TelemetrySnapshot) { s.BytesPerReq = 9000 }), 0},
		// churn: under two requests per accepted connection, point 2
		{"churn just under 2", churn(1.9), 0},
		{"churn at 2", churn(2), 2},
		{"churn at 2 under the floor", with(churn(2), func(s *TelemetrySnapshot) { s.ThroughputRPS, s.AcceptRate = 999, 800 }), 0},
		{"keep-alive at 2 is not churn", with(shapeSnap(2), func(s *TelemetrySnapshot) { s.AcceptRate = 5000 }), 0},
		{"exactly two requests per connection is not churn", with(shapeSnap(2), func(s *TelemetrySnapshot) { s.ThroughputRPS, s.AcceptRate = 20000, 10000 }), 0},
		{"churn with a 4 KiB body takes the lower of the classes", with(churn(2), func(s *TelemetrySnapshot) { s.BytesReadPerReq, s.BytesPerReq = 4200, 4350 }), 2},
		{"churn above the 8 KiB limit never switches", with(churn(60), func(s *TelemetrySnapshot) { s.BytesPerReq = 8200 }), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shapeTick(tc.snap, true, 6); got != tc.want {
				t.Errorf("first recommendation at tick %d, want %d (snapshot %+v)", got, tc.want, tc.snap)
			}
		})
	}
}

// With the table off (newController's default, and the state of every older
// test) the points are the old 24 and 48 whatever the shape.
func TestShapeUpPointsOffKeepsTheOldPointsR4(t *testing.T) {
	for _, tc := range []struct {
		name string
		snap TelemetrySnapshot
		want int
	}{
		{"generic at 12", shapeSnap(12), 0},
		{"generic at 24", shapeSnap(24), 2},
		{"generic at 48", shapeSnap(48), 1},
		{"post-4k at 2", TelemetrySnapshot{ConnsPerWorker: 2, ThroughputRPS: 20000, BytesPerReq: 4350, BytesReadPerReq: 4200}, 0},
	} {
		if got := shapeTick(tc.snap, false, 6); got != tc.want {
			t.Errorf("%s: tick %d, want %d", tc.name, got, tc.want)
		}
	}
}

// The production constants are the ones the unit table above is written for.
func TestShapeUpPointsProductionValuesR4(t *testing.T) {
	c := newController(newMockEngine(engine.Epoll), newMockEngine(engine.IOUring), newSyntheticSampler(), testLogger())
	c.enableShapeUpPoints()
	if c.genericUpThreshold != 12 || c.post4kUpThreshold != 1.9 || c.churnUpThreshold != 2 ||
		c.shapeRPSFloor != 1000 || c.post4kMinReadBytes != 2048 || c.churnMaxReqsPerConn != 2 {
		t.Errorf("production shape constants: generic %v post-4k %v churn %v floor %v post-4k read %v churn reqs/conn %v",
			c.genericUpThreshold, c.post4kUpThreshold, c.churnUpThreshold, c.shapeRPSFloor, c.post4kMinReadBytes, c.churnMaxReqsPerConn)
	}
	if c.upThreshold != 24 || c.highWatermark != 48 || c.largePayloadBytes != 8192 {
		t.Errorf("the unconditional points moved: up %v fast %v large payload %v", c.upThreshold, c.highWatermark, c.largePayloadBytes)
	}
}

// The sampler fills BytesReadPerReq from the read bytes alone.
func TestSamplerFillsBytesReadPerReqR4(t *testing.T) {
	m := newMockEngine(engine.Epoll)
	s := newLiveSampler(nil)
	t0 := time.Now()
	s.clock = func() time.Time { return t0 }
	m.SetMetrics(engine.EngineMetrics{Workers: 4})
	s.Sample(m) // baseline
	s.clock = func() time.Time { return t0.Add(time.Second) }
	m.SetMetrics(engine.EngineMetrics{Workers: 4, RequestCount: 1000, BytesRead: 4_200_000, BytesWritten: 150_000, AcceptCount: 10})
	snap := s.Sample(m)
	if snap.BytesReadPerReq != 4200 {
		t.Errorf("BytesReadPerReq %v, want 4200", snap.BytesReadPerReq)
	}
	if snap.BytesPerReq != 4350 {
		t.Errorf("BytesPerReq %v, want 4350 (read plus written, unchanged)", snap.BytesPerReq)
	}
}

// HARD 4 and HARD 9 at the new up points: a load that comes and goes (5 s of
// load, then quiet, repeated for an hour of simulated seconds) with the
// production cooldown (30 s), idle window (60 s) and the oscillation lock
// (3 switches in 5 minutes lock for 5 minutes) must switch at most 36 times an
// hour, whatever the shape and so whatever the up point (12, 1.9, 2), and must
// serve each burst on io_uring once the burst is long enough to have switched.
func TestShapeCyclesStayWithinTheFlappingBoundR4(t *testing.T) {
	post4k := TelemetrySnapshot{ThroughputRPS: 20000, BytesPerReq: 4350, BytesReadPerReq: 4200, AcceptRate: 10}
	churn := TelemetrySnapshot{ThroughputRPS: 20000, BytesPerReq: 260, BytesReadPerReq: 120, AcceptRate: 15000}
	generic := TelemetrySnapshot{ThroughputRPS: 20000, BytesPerReq: 250, BytesReadPerReq: 120, AcceptRate: 10}
	for _, tc := range []struct {
		name   string
		snap   TelemetrySnapshot
		cpw    float64 // connections per loop of the load phase: the shape's up point
		period int     // seconds from one burst to the next
		burst  int     // seconds of load in each burst
	}{
		{"generic at 12", generic, 12, 70, 5},
		{"post-4k at 1.9", post4k, 1.9, 70, 5},
		{"churn at 2", churn, 2, 70, 5},
		{"post-4k at 1.9, bursts every 100 s", post4k, 1.9, 100, 5},
		{"generic at 12, bursts every 40 s", generic, 12, 40, 5},
		// the worst periodic case found by simulation: a burst long enough to pass the
		// cooldown, then just over the idle window of quiet: 35, one under the bound
		{"generic at 12, 17 s bursts every 106 s", generic, 12, 106, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The controller alone, on the test's own clock: performSwitch records a
			// switch at the wall clock, which would put the oscillation lock out of
			// step with the simulated seconds.
			epollEng, iouEng := newMockEngine(engine.Epoll), newMockEngine(engine.IOUring)
			sampler := newSyntheticSampler()
			c := newController(epollEng, iouEng, sampler, testLogger())
			c.cooldown = 30 * time.Second
			c.idleWindow = testIdleWindow
			c.idleMaxRequestsPerSec = idleMaxRequestsPerSec
			c.idleMaxBytesPerSec = idleMaxBytesPerSec
			c.enableShapeUpPoints()
			t0 := time.Now()
			switches, burstsOnIOUring, bursts := 0, 0, 0
			for s := 0; s < 3600; s++ {
				now := t0.Add(time.Duration(s) * time.Second)
				loadPhase := s%tc.period < tc.burst
				if s%tc.period == 0 {
					bursts++
				}
				snap := TelemetrySnapshot{}
				if loadPhase {
					snap = tc.snap
					snap.ConnsPerWorker = tc.cpw
					addActivity(c.activeEngine().(*mockEngine), 20000, 20000*uint64(snap.BytesPerReq))
				}
				sampler.Set(engine.Epoll, snap)
				sampler.Set(engine.IOUring, snap)
				if c.evaluate(now, false) {
					c.recordSwitch(now)
					switches++
				}
				if loadPhase && s%tc.period == tc.burst-1 && c.activeEngine().Type() == engine.IOUring {
					burstsOnIOUring++
				}
			}
			if switches > 36 {
				t.Errorf("%d switches in an hour, the bound is 36", switches)
			}
			if switches < 1 {
				t.Errorf("%d switches in an hour: the cycle never switched at all", switches)
			}
			// Bursts closer than the idle window (40 s against 60 s) never leave the
			// server idle: it goes up once and stays on io_uring, as v1.5.11 did.
			if tc.period < 60 && switches != 1 {
				t.Errorf("bursts every %d s (under the 60 s idle window): %d switches, want exactly the one up switch", tc.period, switches)
			}
			if burstsOnIOUring == 0 {
				t.Errorf("no burst of %d was served on io_uring", bursts)
			}
			t.Logf("%s: %d switches in an hour, %d of %d bursts ended on io_uring", tc.name, switches, burstsOnIOUring, bursts)
		})
	}
}
