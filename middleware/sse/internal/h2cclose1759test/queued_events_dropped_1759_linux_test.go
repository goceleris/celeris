//go:build linux

package h2cclose1759test

import (
	"runtime"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// What the godoc of Client.Close and BrokerPolicyClose says (celeris#1759): after
// them the events still in the Client's queue are dropped; a client that reads gets
// what had already been written, then END_STREAM. (After ClientPolicyClose it first
// gets the queued events: TestH2CReadingClientGetsEverythingAfterClose1759.)
//
// Why they are dropped: Client.drain returns at the next queued event when the
// Client is no longer open (Client.Close sets it closed under the lock the drain
// writes under), and Client.Close ends the response with END_STREAM, so nothing the
// drain wrote after it would reach the client.
//
// The cells (every engine cells1759 gives, at WriteTimeout -1, the short bound):
//
//   - client-close: MaxQueueDepth 4 and no OnSlowClient (no policy runs). The handler
//     Sends event 1, which the drain takes and parks in for the client's window
//     (waitParked1759 says it is parked), then 4 more: the queue is FULL (QueueDepth
//     is polled to 4). Another goroutine calls Client.Close: the lock is held by the
//     parked write, so Close waits for it (and sets the abort intent) and the handler
//     waits for Close to return (otherwise its teardown, which flushes the queue,
//     would take the lock first). Then the client reads in steps of 100 bytes
//     (readerSteps), which is less than one 148-byte event per step;
//   - broker-close: a Broker subscriber (SubscriberBuffer 2) whose OnSlowSubscriber
//     answers BrokerPolicyClose; event 1 parks the subscriber's drain, events 2 and 3
//     fill its buffer, event 4 overflows it and the policy's Close (the Broker's
//     `go c.Close()`) waits for the lock. The subscriber was handed 3 events.
//
// Assertions: the stream ends with END_STREAM and ZERO RST_STREAM; the events that
// arrive are whole (nothing left over), in order from the first, at least 1 and
// FEWER than were queued (5, resp. 3); no DATA frame and no event after the
// END_STREAM (the client keeps granting for 8 steps after it: that is where a drain
// that ignored the state would show itself); Close returns nil; OnDisconnect ran;
// no goroutine left.
//
// Why "at least 1 and fewer", not exactly 1: the write of event 1 was in flight, so
// it completes; the drain then takes the lock again for event 2 before the waiting
// Close is scheduled (the mutex is in normal mode, a woken waiter competes with the
// goroutine that is running), and with steps of 100 bytes the write of event 2
// cannot complete in the step that finished event 1 (52 bytes of window are left),
// so it parks holding the lock; the Close, which has by then failed to get the lock
// after more than 1 ms, makes the mutex starving: it gets the lock at the next
// unlock, that is after event 2. So 1 or 2 events arrive, never the queue: inference
// from sync.Mutex's rules, which is what remains racy (and why the bound is "fewer
// than queued", not an exact count).
//
// It FAILS against a drain that flushes the queue whatever the state (the `if
// c.state != clientOpen { unlock; return }` of Client.drain deleted: built as
// t7bin15/newpkg-flush.test): Close still takes the lock, sets the state and sends
// END_STREAM, but the drain, which no longer looks, goes on taking events from the
// queue and writing them: they go out as DATA frames AFTER the END_STREAM (the
// stream's write path does not refuse a write after EndOutbound; the h2 stream is
// still live for the grants), so the client, which keeps granting for 8 steps after
// the end, receives more than 2 events (3 more of the 5, or 1 more of the 3) and DATA
// frames after the end: the "DATA frames after the end" and the "fewer than" checks
// fail. The first check is the sharper one.
func TestH2CQueuedEventsAreDroppedAfterClose1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, shape := range []string{"client-close", "broker-close"} {
			t.Run(cell.name+"/"+shape+"/"+wtName1759(-1), func(t *testing.T) {
				useBound1759(t, shortBound1759)
				r := newRec1759()
				var (
					queued int // events handed to the Client (or the subscriber)
					h      celeris.HandlerFunc
					pub    func() // broker: publishes until the policy answered
				)
				switch shape {
				case "client-close":
					queued = 5
					h = sse.New(sse.Config{
						HeartbeatInterval: -1,
						MaxQueueDepth:     4,
						OnDisconnect:      r.onDisconnect,
						Handler: func(client *sse.Client) {
							if err := client.Send(sse.Event{Data: eventData1759(1)}); err != nil {
								return
							}
							// The drain has taken event 1 and is parked in its write.
							waitParked1759(t)
							for i := 2; i <= 5; i++ {
								if err := client.Send(sse.Event{Data: eventData1759(i)}); err != nil {
									return
								}
							}
							for deadline := time.Now().Add(5 * time.Second); client.QueueDepth() != 4; time.Sleep(time.Millisecond) {
								if time.Now().After(deadline) {
									t.Errorf("the queue holds %d events, want 4 (full)", client.QueueDepth())
									return
								}
							}
							closeDone := make(chan struct{})
							go func() {
								defer close(closeDone)
								r.markClose()
								r.closeRet <- client.Close()
							}()
							select { // the teardown flushes the queue: not before Close has returned
							case <-closeDone:
							case <-time.After(10 * time.Second):
							}
						},
					})
				default:
					queued = 3
					b := sse.NewBroker(sse.BrokerConfig{
						SubscriberBuffer: 2,
						OnSlowSubscriber: func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
							r.slow.Add(1)
							r.markClose()
							return sse.BrokerPolicyClose
						},
					})
					t.Cleanup(b.Close)
					h = sse.New(sse.Config{
						HeartbeatInterval: -1,
						OnDisconnect:      r.onDisconnect,
						Handler: func(client *sse.Client) {
							unsub := b.Subscribe(client)
							defer unsub()
							r.subscribed <- struct{}{}
							<-client.Context().Done()
						},
					})
					pub = func() {
						b.Publish(sse.Event{Data: eventData1759(1)})
						waitParked1759(t) // the subscriber's drain has taken event 1 and is parked
						b.Publish(sse.Event{Data: eventData1759(2)})
						b.Publish(sse.Event{Data: eventData1759(3)})
						b.Publish(sse.Event{Data: eventData1759(4)}) // overflows the buffer: the policy answers Close
					}
				}
				addr, shutdown := serve1759(t, cell, -1, h)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				if pub != nil {
					select {
					case <-r.subscribed:
					case <-time.After(5 * time.Second):
						t.Fatal("the subscriber never subscribed")
					}
					pub()
				}
				for deadline := time.Now().Add(10 * time.Second); r.closeAt.Load() == 0; time.Sleep(2 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the Close answer was not given")
					}
				}
				time.Sleep(50 * time.Millisecond) // the Close has the intent set and waits for the lock
				if ev, ended := c.await(50 * time.Millisecond); ended {
					t.Fatalf("the stream ended %s at the Close, before the client granted anything", ev)
				}
				stop := make(chan struct{})
				defer close(stop)
				c.readerSteps(100, readEvery1759(), 0, stop)
				ev, ok := c.await(readBound1759)
				if !ok {
					t.Fatalf("the stream did not end within %v", readBound1759)
				}
				// Eight more steps: a drain that ignored the state would write the rest of
				// its queue now, after the END_STREAM.
				time.Sleep(8 * readEvery1759())
				events, rest := parseEvents1759(c.received())
				rsts, _, after := c.counts()
				t.Logf("ended: %s after %d events of %d queued, %d bytes left over, %d DATA frames after the end", ev, len(events), queued, len(rest), after)
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM after what had been written", ev)
				}
				if rsts != 0 {
					t.Errorf("%d RST_STREAM frames, want none", rsts)
				}
				if rest != "" {
					t.Errorf("an event cut short: %q", rest)
				}
				if len(events) < 1 || len(events) >= queued {
					t.Errorf("%d events arrived, want at least 1 (the write in flight) and fewer than the %d queued: what was queued must be dropped after Close", len(events), queued)
				}
				for i, e := range events {
					if want := eventData1759(i + 1); e != want {
						t.Errorf("event %d is %.24q, want %.24q: events must arrive whole and in order from the first", i+1, e, want)
						break
					}
				}
				if after != 0 {
					t.Errorf("%d DATA frames after the END_STREAM: the drain wrote after Close", after)
				}
				if shape == "client-close" {
					select {
					case err := <-r.closeRet:
						if err != nil {
							t.Errorf("Client.Close returned %v, want nil", err)
						}
					case <-time.After(2 * time.Second):
						t.Error("Client.Close did not return")
					}
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}
