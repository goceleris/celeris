//go:build linux

package adaptive

import (
	"bytes"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// The switch up decides on the connections the switch would move: the open
// connections less detached streams (WebSocket, SSE) and HTTP/2 connections,
// which stay on epoll. The switch back keeps the raw count. These tests drive
// the real liveSampler over fake engines, one of which offers the count the
// epoll engine offers (NonMovableConns) and one of which does not (a control
// arm: the same load on it must switch, or the test proves nothing).

// nmEngine is a mock engine that reports how many of its connections a switch
// cannot move, as the epoll engine does.
type nmEngine struct {
	*mockEngine
	nm atomic.Int64
}

func newNMEngine(et engine.EngineType, nonMovable int64) *nmEngine {
	e := &nmEngine{mockEngine: newMockEngine(et)}
	e.nm.Store(nonMovable)
	return e
}

func (e *nmEngine) NonMovableConns() int64 { return e.nm.Load() }

// cellLoad is one tick's traffic of a benchmark cell.
type cellLoad struct {
	reqs     uint64 // requests in the tick (RPS, the clock advances a second a tick)
	readPer  uint64 // bytes read per request
	writePer uint64 // bytes written per request
	accepts  uint64 // connections accepted in the tick
}

// smallGET is a small request and response at 2000 a second, keep-alive: the
// "generic" class of the shape table (point 12).
var smallGET = cellLoad{reqs: 2000, readPer: 120, writePer: 130}

// upCell runs an epoll-active controller over act (with `workers` loops and
// `active` open connections) for up to maxTicks one-second ticks and returns
// the 1-based tick of the first switch recommendation, 0 for none. shapes turns
// the shape table on (production). The sampler's clock steps a second a tick,
// and the first tick has no baseline (its rate is 0), as in production.
func upCell(act interface {
	engine.Engine
	SetMetrics(engine.EngineMetrics)
	Metrics() engine.EngineMetrics
}, workers int, active int64, load cellLoad, shapes bool, maxTicks int, logger *slog.Logger) int {
	act.SetMetrics(engine.EngineMetrics{Workers: workers, ActiveConnections: active})
	clk := &stepClock{t: time.Now()}
	live := newLiveSampler(nil)
	live.clock = clk.now
	c := newController(act, newMockEngine(engine.IOUring), live, logger)
	c.cooldown = 0
	if shapes {
		c.enableShapeUpPoints()
	}
	t0 := clk.now()
	for i := 0; i < maxTicks; i++ {
		clk.advance(time.Second)
		m := act.Metrics()
		m.RequestCount += load.reqs
		m.BytesRead += load.reqs * load.readPer
		m.BytesWritten += load.reqs * load.writePer
		m.AcceptCount += load.accepts
		act.SetMetrics(m)
		if c.evaluate(t0.Add(time.Duration(i)*time.Second), false) {
			return i + 1
		}
	}
	return 0
}

func TestSamplerFillsNonMovableAndWorkers(t *testing.T) {
	run := func(eng engine.Engine, workers int, active int64) TelemetrySnapshot {
		eng.(interface{ SetMetrics(engine.EngineMetrics) }).SetMetrics(engine.EngineMetrics{Workers: workers, ActiveConnections: active})
		return newLiveSampler(nil).Sample(eng)
	}
	t.Run("counted out", func(t *testing.T) {
		s := run(newNMEngine(engine.Epoll, 128), 16, 192)
		if s.NonMovableConnections != 128 || s.Workers != 16 {
			t.Fatalf("NonMovableConnections %d Workers %d, want 128 and 16", s.NonMovableConnections, s.Workers)
		}
		if got := s.MovableConnsPerWorker(); got != 4.0 {
			t.Errorf("MovableConnsPerWorker %v, want 4 (64 over 16 loops)", got)
		}
		if s.ConnsPerWorker != 12.0 || s.ActiveConnections != 192 {
			t.Errorf("the raw figures moved: ConnsPerWorker %v ActiveConnections %d, want 12 and 192", s.ConnsPerWorker, s.ActiveConnections)
		}
		if s.MovableConnections() != 64 {
			t.Errorf("MovableConnections %d, want 64", s.MovableConnections())
		}
	})
	t.Run("clamped to the open connections", func(t *testing.T) {
		s := run(newNMEngine(engine.Epoll, 500), 16, 192)
		if s.NonMovableConnections != 192 || s.MovableConnsPerWorker() != 0 {
			t.Errorf("NonMovableConnections %d MovableConnsPerWorker %v, want 192 and 0", s.NonMovableConnections, s.MovableConnsPerWorker())
		}
		if s := run(newNMEngine(engine.Epoll, -3), 16, 192); s.NonMovableConnections != 0 || s.MovableConnsPerWorker() != 12 {
			t.Errorf("a negative count: NonMovableConnections %d MovableConnsPerWorker %v, want 0 and 12", s.NonMovableConnections, s.MovableConnsPerWorker())
		}
	})
	t.Run("an engine without the count", func(t *testing.T) {
		s := run(newMockEngine(engine.Epoll), 16, 192)
		if s.NonMovableConnections != 0 || s.MovableConnsPerWorker() != 12 {
			t.Errorf("NonMovableConnections %d MovableConnsPerWorker %v, want 0 and the raw 12", s.NonMovableConnections, s.MovableConnsPerWorker())
		}
	})
	t.Run("a snapshot built by hand", func(t *testing.T) {
		s := TelemetrySnapshot{ConnsPerWorker: 7.5}
		if s.MovableConnsPerWorker() != 7.5 {
			t.Errorf("MovableConnsPerWorker %v, want the raw 7.5 (no workers, nothing counted out)", s.MovableConnsPerWorker())
		}
	})
	t.Run("exactly on a threshold", func(t *testing.T) {
		// 192 movable of 16 loops is 12 exactly, whatever the streams on top.
		s := TelemetrySnapshot{ActiveConnections: 192 + 1000, NonMovableConnections: 1000, Workers: 16}
		if s.MovableConnsPerWorker() != 12.0 {
			t.Errorf("MovableConnsPerWorker %v, want exactly 12", s.MovableConnsPerWorker())
		}
	})
}

// The failing cell of the bug: 128 SSE streams beside 64 GETs on 16 loops is
// 12 connections a loop raw, and 4 movable. Without the count it switched at
// the third tick (the first has no rate, the second is the first at the shape
// table's point 12, the third is the second); with it, it never does.
func TestStreamsBesideGETsDoNotSwitchUp(t *testing.T) {
	const loops, streams, gets = 16, 128, 64
	if got := upCell(newMockEngine(engine.Epoll), loops, streams+gets, smallGET, true, 120, testLogger()); got != 3 {
		t.Fatalf("CONTROL ARM: the same cell on an engine that counts nothing out switched at tick %d, want 3", got)
	}
	if got := upCell(newNMEngine(engine.Epoll, streams), loops, streams+gets, smallGET, true, 120, testLogger()); got != 0 {
		t.Errorf("128 streams + 64 GETs on 16 loops switched at tick %d, want never (4 movable per loop)", got)
	}
}

// A server that holds only streams (or only h2 connections) never switches up,
// at any count, the fast path's included. Every cell has a control arm with
// nothing counted out, which must switch (the cells under the point are left
// out: nothing switches there either way).
func TestStreamsOnlyNeverSwitchUp(t *testing.T) {
	const loops = 16
	cells := 0
	for _, conns := range []int64{192, 384, 767, 768, 1024, 2000, 10000} {
		for _, shapes := range []bool{false, true} {
			point := 24
			if shapes {
				point = 12
			}
			want := 0
			switch {
			case conns >= 48*loops:
				want = 1 // the fast path
			case conns >= 24*loops:
				want = 2 // the old sustained point, met on the first tick whatever the rate
			case conns >= int64(point*loops) && shapes:
				want = 3 // the first tick has no rate, so a shape point is met at the third
			case conns >= int64(point*loops):
				want = 2
			}
			if want == 0 {
				continue
			}
			cells++
			if got := upCell(newMockEngine(engine.Epoll), loops, conns, smallGET, shapes, 6, testLogger()); got != want {
				t.Errorf("CONTROL ARM, %d connections, shapes=%v: switched at tick %d, want %d", conns, shapes, got, want)
			}
			if got := upCell(newNMEngine(engine.Epoll, conns), loops, conns, smallGET, shapes, 120, testLogger()); got != 0 {
				t.Errorf("%d streams and nothing else, shapes=%v: switched at tick %d, want never", conns, shapes, got)
			}
		}
	}
	if cells < 8 {
		t.Fatalf("only %d cells had a control arm that switches", cells)
	}
}

// The count enters every up point: the old 24 and 48 and the shape table's 12,
// 1.9 and 2, each with streams on top of the movable connections. Just under a
// point never switches even though the raw count is far over it; at the point
// it does.
func TestUpDecisionCountsOnlyWhatMoves(t *testing.T) {
	const loops, streams = 16, 128
	post4k := cellLoad{reqs: 2000, readPer: 4200, writePer: 150}
	churn := cellLoad{reqs: 2000, readPer: 120, writePer: 130, accepts: 1500}
	for _, tc := range []struct {
		name    string
		load    cellLoad
		shapes  bool
		movable int64
		want    int // tick of the first recommendation, 0 = never
	}{
		// the old points, shape table off: 24 a loop over two ticks, 48 on one
		{"old 24 just under", smallGET, false, 24*loops - 1, 0},
		{"old 24", smallGET, false, 24 * loops, 2},
		{"old 48 just under", smallGET, false, 48*loops - 1, 2},
		{"old 48, the fast path", smallGET, false, 48 * loops, 1},
		// the shape table: the first tick has no rate, so a shape point is met at the third
		{"generic 12 just under", smallGET, true, 12*loops - 1, 0},
		{"generic 12", smallGET, true, 12 * loops, 3},
		{"the fast path stays 48 with the table on", smallGET, true, 48 * loops, 1},
		{"post-4k 1.9 just under", post4k, true, 30, 0}, // 1.875
		{"post-4k 1.9", post4k, true, 31, 3},            // 1.9375
		{"churn 2 just under", churn, true, 31, 0},
		{"churn 2", churn, true, 32, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := tc.movable + streams
			if got := upCell(newNMEngine(engine.Epoll, streams), loops, active, tc.load, tc.shapes, 8, testLogger()); got != tc.want {
				t.Errorf("%d movable + %d streams: switched at tick %d, want %d", tc.movable, streams, got, tc.want)
			}
			// The control arm is the same movable connections with nothing beside them:
			// it must agree, so the streams changed nothing.
			if got := upCell(newMockEngine(engine.Epoll), loops, tc.movable, tc.load, tc.shapes, 8, testLogger()); got != tc.want {
				t.Errorf("CONTROL ARM: %d connections and no streams: switched at tick %d, want %d", tc.movable, got, tc.want)
			}
		})
	}
	// 384 GETs + 128 streams is 24 movable a loop: two ticks. 383 is not: never, although raw is 31.9.
	if got := upCell(newNMEngine(engine.Epoll, 128), 16, 384+128, smallGET, false, 6, testLogger()); got != 2 {
		t.Errorf("384 GETs + 128 streams: tick %d, want 2", got)
	}
	if got := upCell(newNMEngine(engine.Epoll, 128), 16, 383+128, smallGET, false, 6, testLogger()); got != 0 {
		t.Errorf("383 GETs + 128 streams: tick %d, want never", got)
	}
}

// The decision follows the movable count tick by tick: 191 GETs beside 128
// streams hold for many ticks (11.9 a loop), one more GET and it switches.
func TestUpDecisionFollowsTheMovableCount(t *testing.T) {
	const loops = 16
	act := newNMEngine(engine.Epoll, 128)
	act.SetMetrics(engine.EngineMetrics{Workers: loops, ActiveConnections: 128 + 191})
	clk := &stepClock{t: time.Now()}
	live := newLiveSampler(nil)
	live.clock = clk.now
	c := newController(act, newMockEngine(engine.IOUring), live, testLogger())
	c.cooldown = 0
	c.enableShapeUpPoints()
	t0 := clk.now()
	tick := func(i int) bool {
		clk.advance(time.Second)
		addActivity(act.mockEngine, 2000, 2000*250)
		return c.evaluate(t0.Add(time.Duration(i)*time.Second), false)
	}
	for i := 0; i < 20; i++ {
		if tick(i) {
			t.Fatalf("switched at tick %d with 191 movable of 319 (11.9 a loop)", i+1)
		}
	}
	m := act.Metrics()
	m.ActiveConnections = 128 + 192
	act.SetMetrics(m)
	got := 0
	for i := 20; i < 26 && got == 0; i++ {
		if tick(i) {
			got = i - 19
		}
	}
	if got == 0 || got > 2 {
		t.Errorf("one more movable connection (12 a loop): switched at tick %d after the change, want within 2", got)
	}
}

// The switch back keeps the raw count: what the io_uring engine says about
// non-movable connections changes nothing.
func TestSwitchBackKeepsRawCount(t *testing.T) {
	const loops = 16
	for _, tc := range []struct {
		name   string
		active int64
		nm     int64
		want   int // tick of the switch back, 0 = stays
	}{
		{"under 12 a loop raw", 176, 0, 2},
		{"under 12 a loop raw, most of them streams", 176, 150, 2},
		{"12 a loop raw", 192, 0, 0},
		{"12 a loop raw, all of them streams: still raw", 192, 192, 0},
		{"over 12 a loop raw, 3 of them movable", 400, 370, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(iou interface {
				engine.Engine
				SetMetrics(engine.EngineMetrics)
			}) int {
				iou.SetMetrics(engine.EngineMetrics{Workers: loops, ActiveConnections: tc.active})
				c := newController(newMockEngine(engine.Epoll), iou, newLiveSampler(nil), testLogger())
				c.cooldown = 0
				c.state.activeIsPrimary = false
				t0 := time.Now()
				for i := 0; i < 6; i++ {
					if c.evaluate(t0.Add(time.Duration(i)*time.Second), false) {
						return i + 1
					}
				}
				return 0
			}
			if got := run(newNMEngine(engine.IOUring, tc.nm)); got != tc.want {
				t.Errorf("io_uring with %d connections, %d counted out: switch back at tick %d, want %d", tc.active, tc.nm, got, tc.want)
			}
			if got := run(newMockEngine(engine.IOUring)); got != tc.want {
				t.Errorf("CONTROL ARM: io_uring with %d connections and no count: switch back at tick %d, want %d", tc.active, got, tc.want)
			}
		})
	}
}

// The switch line carries the raw figure under its old name and the movable
// figures beside it, for the up switch (fast path and sustained), the error
// revert and the switch back.
func TestSwitchLineCarriesRawAndMovable(t *testing.T) {
	check := func(t *testing.T, buf *bytes.Buffer, raw, movableCPW float64, nm, movable, active int64) {
		t.Helper()
		line := switchLine856(t, buf)
		for k, want := range map[string]float64{
			"conns_per_worker":         raw,
			"movable_conns_per_worker": movableCPW,
			"non_movable_connections":  float64(nm),
			"movable_connections":      float64(movable),
			"active_connections":       float64(active),
		} {
			if got, ok := line[k].(float64); !ok || got != want {
				t.Errorf("%s = %v, want %v (line %v)", k, line[k], want, line)
			}
		}
	}
	jsonLogger := func() (*slog.Logger, *bytes.Buffer) {
		var buf bytes.Buffer
		return slog.New(slog.NewJSONHandler(&buf, nil)), &buf
	}
	t.Run("sustained", func(t *testing.T) {
		lg, buf := jsonLogger()
		// 512 open, 128 streams: 32 raw, 24 movable a loop: the old sustained point.
		if got := upCell(newNMEngine(engine.Epoll, 128), 16, 512, smallGET, false, 6, lg); got != 2 {
			t.Fatalf("switched at tick %d, want 2", got)
		}
		check(t, buf, 32, 24, 128, 384, 512)
	})
	t.Run("fast path", func(t *testing.T) {
		lg, buf := jsonLogger()
		// 896 open, 128 streams: 56 raw, 48 movable a loop.
		if got := upCell(newNMEngine(engine.Epoll, 128), 16, 896, smallGET, false, 6, lg); got != 1 {
			t.Fatalf("switched at tick %d, want 1", got)
		}
		check(t, buf, 56, 48, 128, 768, 896)
	})
	t.Run("nothing counted out", func(t *testing.T) {
		lg, buf := jsonLogger()
		if got := upCell(newMockEngine(engine.Epoll), 16, 384, smallGET, false, 6, lg); got != 2 {
			t.Fatalf("switched at tick %d, want 2", got)
		}
		check(t, buf, 24, 24, 0, 384, 384)
	})
	t.Run("switch back", func(t *testing.T) {
		lg, buf := jsonLogger()
		iou := newNMEngine(engine.IOUring, 100)
		iou.SetMetrics(engine.EngineMetrics{Workers: 16, ActiveConnections: 160})
		c := newController(newMockEngine(engine.Epoll), iou, newLiveSampler(nil), lg)
		c.cooldown = 0
		c.state.activeIsPrimary = false
		t0 := time.Now()
		switched := false
		for i := 0; i < 4 && !switched; i++ {
			switched = c.evaluate(t0.Add(time.Duration(i)*time.Second), false)
		}
		if !switched {
			t.Fatal("no switch back")
		}
		check(t, buf, 10, 3.75, 100, 60, 160)
	})
	t.Run("error revert", func(t *testing.T) {
		lg, buf := jsonLogger()
		iou := newNMEngine(engine.IOUring, 30)
		clk := &stepClock{t: time.Now()}
		live := newLiveSampler(nil)
		live.clock = clk.now
		c := newController(newMockEngine(engine.Epoll), iou, live, lg)
		c.cooldown = 0
		c.state.activeIsPrimary = false
		c.loadDownRevert = false
		base := engine.EngineMetrics{RequestCount: 1000, ActiveConnections: 80, Workers: 1}
		iou.SetMetrics(base)
		now := time.Now()
		c.evaluate(now, false)
		clk.advance(5 * time.Millisecond)
		m := base
		m.RequestCount += 10
		m.ErrorHandler = 100
		m.ErrorCount = 100
		iou.SetMetrics(m)
		if !c.evaluate(now.Add(time.Second), false) {
			t.Fatal("no error-rate revert")
		}
		check(t, buf, 80, 50, 30, 50, 80)
	})
}

// The flapping bound (36 switches an hour) with streams open: the same cycle as
// the shape cycles' flapping test, with streams open throughout. The movable count equals the old figure, so the
// switches are the same in number and within the bound; a load that is streams
// alone never switches.
func TestFlappingBoundWithNonMovable(t *testing.T) {
	generic := TelemetrySnapshot{ThroughputRPS: 20000, BytesPerReq: 250, BytesReadPerReq: 120, AcceptRate: 10}
	post4k := TelemetrySnapshot{ThroughputRPS: 20000, BytesPerReq: 4350, BytesReadPerReq: 4200, AcceptRate: 10}
	churn := TelemetrySnapshot{ThroughputRPS: 20000, BytesPerReq: 260, BytesReadPerReq: 120, AcceptRate: 15000}
	const workers = 10
	simulate := func(shape TelemetrySnapshot, movable int64, streams int64, period, burst int) int {
		epollEng, iouEng := newMockEngine(engine.Epoll), newMockEngine(engine.IOUring)
		sampler := newSyntheticSampler()
		c := newController(epollEng, iouEng, sampler, testLogger())
		c.cooldown = 30 * time.Second
		c.idleWindow = testIdleWindow
		c.idleMaxRequestsPerSec = idleMaxRequestsPerSec
		c.idleMaxBytesPerSec = idleMaxBytesPerSec
		c.enableShapeUpPoints()
		t0 := time.Now()
		switches := 0
		for s := 0; s < 3600; s++ {
			now := t0.Add(time.Duration(s) * time.Second)
			snap := TelemetrySnapshot{}
			if s%period < burst {
				snap = shape
				snap.ActiveConnections = movable + streams
				snap.NonMovableConnections = streams
				snap.Workers = workers
				snap.ConnsPerWorker = float64(movable+streams) / workers
				addActivity(c.activeEngine().(*mockEngine), 20000, 20000*uint64(snap.BytesPerReq))
			}
			sampler.Set(engine.Epoll, snap)
			sampler.Set(engine.IOUring, snap)
			if c.evaluate(now, false) {
				c.recordSwitch(now)
				switches++
			}
		}
		return switches
	}
	for _, tc := range []struct {
		name    string
		shape   TelemetrySnapshot
		movable int64 // at the shape's up point over 10 loops
		period  int
		burst   int
	}{
		{"generic at 12", generic, 120, 70, 5},
		{"post-4k at 1.9", post4k, 19, 70, 5},
		{"churn at 2", churn, 20, 70, 5},
		{"generic at 12, 17 s bursts every 106 s", generic, 120, 106, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain := simulate(tc.shape, tc.movable, 0, tc.period, tc.burst)
			withStreams := simulate(tc.shape, tc.movable, 200, tc.period, tc.burst)
			if plain < 1 {
				t.Fatalf("the cycle never switched at all")
			}
			if withStreams != plain {
				t.Errorf("%d switches with 200 streams open, %d without: the streams changed the cycle", withStreams, plain)
			}
			if withStreams > 36 {
				t.Errorf("%d switches in an hour with streams open, the bound is 36", withStreams)
			}
			if got := simulate(tc.shape, 0, 200+tc.movable, tc.period, tc.burst); got != 0 {
				t.Errorf("streams alone switched %d times, want 0", got)
			}
		})
	}
}
