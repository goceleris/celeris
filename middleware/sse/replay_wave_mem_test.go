package sse

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
	"github.com/goceleris/celeris/middleware/store"
)

// A reconnect wave: many clients come back at once with an old Last-Event-ID, and
// the heap the server holds for them at its peak is measured. By default it is a
// small wave (50 clients, 10,000 events retained in a ring) that must be served
// completely and hold less than 16 MB at its peak: the catch-up reads the store in
// pieces, and a replay that held every missed event of every client at once would
// hold about 28 MB (50 x 10,000 x 56 bytes) and fail. With CELERIS_REPLAY_WAVE set
// it is a measurement, with no bound, of the wave the environment describes:
//
//	CELERIS_REPLAY_WAVE=ring CELERIS_WAVE_RETAIN=10000 CELERIS_WAVE_CLIENTS=2000 \
//	    go test ./middleware/sse -run TestReplayWaveMemory -v
//
// (CELERIS_REPLAY_WAVE is ring or kv.) The streams write to a counting sink, so
// the heap is the replay's, not the client's, and each write takes the time a
// client on a network would take (100 us and 100 MB/s); GOGC is lowered to 10 for
// the run so that uncollected garbage does not stand for live memory.

type waveSink struct {
	events atomic.Int64
	bytes  atomic.Int64
}

func (w *waveSink) WriteResponse(*stream.Stream, int, [][2]string, []byte) error { return nil }
func (w *waveSink) WriteHeader(*stream.Stream, int, [][2]string) error           { return nil }
func (w *waveSink) Write(_ *stream.Stream, data []byte) error {
	w.events.Add(int64(bytes.Count(data, []byte("\n\n"))))
	w.bytes.Add(int64(len(data)))
	// A client on a network: 100 us a write and 100 MB/s, so a replay holds what
	// it has read for as long as the client takes to take it.
	time.Sleep(100*time.Microsecond + time.Duration(len(data))*10*time.Nanosecond)
	return nil
}
func (w *waveSink) Flush(*stream.Stream) error { return nil }
func (w *waveSink) Close(*stream.Stream) error { return nil }

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

func TestReplayWaveMemory(t *testing.T) {
	kind := os.Getenv("CELERIS_REPLAY_WAVE")
	measure := kind != ""
	if !measure {
		kind = "ring"
	}
	retain := envInt("CELERIS_WAVE_RETAIN", 10000)
	clients := envInt("CELERIS_WAVE_CLIENTS", 50)
	if measure {
		clients = envInt("CELERIS_WAVE_CLIENTS", 2000)
	}
	var st ReplayStore
	switch kind {
	case "ring":
		st = NewRingBuffer(retain)
	case "kv":
		kv := store.NewMemoryKV()
		t.Cleanup(kv.Close)
		var err error
		st, err = NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "wave:", MaxIndex: retain + 1000})
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("CELERIS_REPLAY_WAVE=%q", kind)
	}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for i := range retain {
		b.Publish(Event{Event: "tick", Data: "payload-" + strconv.Itoa(i) + "-0123456789012345678901234567890123456789"})
	}
	want := int64(retain - 1) // the clients' cursor is 1: they miss everything after it

	type client struct {
		ctx  *celeris.Context
		sink *waveSink
	}
	cs := make([]client, clients)
	for i := range cs {
		ctx, _ := celeristest.NewContext("GET", "/events", celeristest.WithHeader("last-event-id", "1"))
		sink := &waveSink{}
		testhooks.Stream(ctx).ResponseWriter = sink
		cs[i] = client{ctx, sink}
	}
	release := make(chan struct{})
	h := New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
		defer b.Subscribe(c)()
		select {
		case <-c.Context().Done():
		case <-release:
		}
	}})

	old := debug.SetGCPercent(10)
	defer debug.SetGCPercent(old)
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	var peak atomic.Uint64
	stopSample := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Go(func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stopSample:
				return
			default:
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peak.Load() {
				peak.Store(ms.HeapAlloc)
			}
			time.Sleep(2 * time.Millisecond)
		}
	})

	start := time.Now()
	var hw sync.WaitGroup
	for i := range cs {
		hw.Go(func() { _ = h(cs[i].ctx) })
	}
	deadline := time.Now().Add(10 * time.Minute)
	for _, c := range cs {
		for c.sink.events.Load() < want {
			if time.Now().After(deadline) || (time.Since(start) > 5*time.Second && clients <= 10) {
				t.Fatalf("a client got %d of %d events (%d bytes)", c.sink.events.Load(), want, c.sink.bytes.Load())
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	elapsed := time.Since(start)
	close(stopSample)
	sampler.Wait()
	var end runtime.MemStats
	runtime.ReadMemStats(&end)
	close(release)
	hw.Wait()
	if over := peak.Load() - base.HeapAlloc; !measure && over > 16<<20 {
		t.Errorf("the wave held %d MB at its peak, want less than 16 MB (a replay that holds all it reads for every client at once would hold about %d MB)", over>>20, clients*retain*56>>20)
	}
	fmt.Printf("WAVE store=%s retained=%d clients=%d events/client=%d elapsed=%v peak_heap_over_base=%dMB total_alloc=%dMB\n",
		kind, retain, clients, want, elapsed.Round(time.Millisecond), (peak.Load()-base.HeapAlloc)>>20, (end.TotalAlloc-base.TotalAlloc)>>20)
}
