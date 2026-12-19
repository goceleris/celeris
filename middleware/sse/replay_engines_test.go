package sse_test

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// replayClient is an HTTP client of the cell's transport: HTTP/1.1 with no
// keep-alive, or prior-knowledge h2c.
func replayClient(c replayCell) *http.Client {
	tr := &http.Transport{DisableKeepAlives: true}
	if c.h2c {
		h2only := new(http.Protocols)
		h2only.SetUnencryptedHTTP2(true)
		tr = &http.Transport{Protocols: h2only}
	}
	return &http.Client{Transport: tr}
}

// replayStream is one open SSE response.
type replayStream struct {
	br     *bufio.Reader
	cancel context.CancelFunc
}

func openReplay(t *testing.T, c replayCell, addr, lastID string) *replayStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	cl := replayClient(c)
	res, err := cl.Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("GET /events: status %d", res.StatusCode)
	}
	if want := map[bool]int{false: 1, true: 2}[c.h2c]; res.ProtoMajor != want {
		t.Fatalf("GET /events over %s, want HTTP/%d", res.Proto, want)
	}
	t.Cleanup(func() { _ = res.Body.Close(); cl.CloseIdleConnections() })
	return &replayStream{br: bufio.NewReader(res.Body), cancel: cancel}
}

// events reads until n events with data, and returns their ids and data.
func (s *replayStream) events(t *testing.T, n int) (ids, data []string) {
	t.Helper()
	var id string
	for len(data) < n {
		line, err := s.br.ReadString('\n')
		if err != nil {
			t.Fatalf("after %d of %d events (ids %v): %v", len(data), n, ids, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if v, ok := strings.CutPrefix(line, "id: "); ok {
			id = v
		}
		if v, ok := strings.CutPrefix(line, "data: "); ok {
			ids, data = append(ids, id), append(data, v)
			id = ""
		}
	}
	return ids, data
}

func waitSubscribers(t *testing.T, b *sse.Broker, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for b.SubscriberCount() != n {
		if time.Now().After(deadline) {
			t.Fatalf("SubscriberCount %d, want %d", b.SubscriberCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func replayHandler(b *sse.Broker) celeris.HandlerFunc {
	return sse.New(sse.Config{
		HeartbeatInterval: -1,
		Handler: func(c *sse.Client) {
			defer b.Subscribe(c)()
			<-c.Context().Done()
		},
	})
}

// TestBrokerReplayAcrossAReconnect: a client that drops and reconnects with its
// last id gets the events published meanwhile, once and in order, then the live
// ones, on every engine, over HTTP/1.1 and h2c. Another client's reconnect from
// 0 gets the Broker's events and nothing else; an id the store does not know is a
// fresh start.
func TestBrokerReplayAcrossAReconnect(t *testing.T) {
	for _, cell := range replayCells(t) {
		t.Run(cell.name, func(t *testing.T) {
			b := sse.NewBroker(sse.BrokerConfig{ReplayStore: sse.NewRingBuffer(100)})
			defer b.Close()
			addr, shutdown := startReplayServer(t, cell, replayHandler(b))
			defer shutdown()

			first := openReplay(t, cell, addr, "")
			waitSubscribers(t, b, 1)
			for i := 1; i <= 3; i++ {
				b.Publish(sse.Event{Data: "m" + strconv.Itoa(i)})
			}
			ids, _ := first.events(t, 3)
			if fmt.Sprint(ids) != "[1 2 3]" {
				t.Fatalf("ids %v, want [1 2 3]", ids)
			}
			first.cancel() // the client goes away
			waitSubscribers(t, b, 0)
			b.Publish(sse.Event{Data: "m4"}) // missed
			b.Publish(sse.Event{Data: "m5"}) // missed

			again := openReplay(t, cell, addr, "3")
			waitSubscribers(t, b, 1)
			b.Publish(sse.Event{Data: "m6"})
			ids, data := again.events(t, 3)
			if fmt.Sprint(ids) != "[4 5 6]" || fmt.Sprint(data) != "[m4 m5 m6]" {
				t.Fatalf("after the reconnect: ids %v data %v, want [4 5 6] [m4 m5 m6]", ids, data)
			}

			// A second client with Last-Event-ID 0 gets the log once: the Broker's events only.
			other := openReplay(t, cell, addr, "0")
			ids, _ = other.events(t, 6)
			if fmt.Sprint(ids) != "[1 2 3 4 5 6]" {
				t.Fatalf("a reconnect from 0 got ids %v, want [1 2 3 4 5 6]", ids)
			}

			// An id the store does not know: live only.
			fresh := openReplay(t, cell, addr, "not-an-id")
			waitSubscribers(t, b, 3)
			b.Publish(sse.Event{Data: "m7"})
			ids, data = fresh.events(t, 1)
			if fmt.Sprint(ids) != "[7]" || fmt.Sprint(data) != "[m7]" {
				t.Fatalf("an unknown id: ids %v data %v, want [7] [m7]", ids, data)
			}
		})
	}
}

// TestBrokerReplayPrivateSendIsNotReplayed: a per-client Send reaches its own
// client only, and no client, whatever Last-Event-ID it sends, receives
// another's (the handler-level store of v1.5.x replayed it from 0).
func TestBrokerReplayPrivateSendIsNotReplayed(t *testing.T) {
	for _, cell := range replayCells(t) {
		t.Run(cell.name, func(t *testing.T) {
			b := sse.NewBroker(sse.BrokerConfig{ReplayStore: sse.NewRingBuffer(100)})
			defer b.Close()
			sent := make(chan struct{}, 1)
			var n int
			addr, shutdown := startReplayServer(t, cell, sse.New(sse.Config{
				HeartbeatInterval: -1,
				Handler: func(c *sse.Client) {
					defer b.Subscribe(c)()
					if c.LastEventID() == "" {
						n++
						_ = c.Send(sse.Event{Data: "private-for-client-" + strconv.Itoa(n)})
						sent <- struct{}{}
					}
					<-c.Context().Done()
				},
			}))
			defer shutdown()

			one := openReplay(t, cell, addr, "")
			<-sent
			waitSubscribers(t, b, 1)
			b.Publish(sse.Event{Data: "public"})
			ids, data := one.events(t, 2)
			if fmt.Sprint(data) != "[private-for-client-1 public]" || fmt.Sprint(ids) != "[ 1]" {
				t.Fatalf("client 1 got ids %v data %v", ids, data)
			}
			two := openReplay(t, cell, addr, "0")
			ids, data = two.events(t, 1)
			if fmt.Sprint(data) != "[public]" || fmt.Sprint(ids) != "[1]" {
				t.Fatalf("a client with Last-Event-ID 0 got ids %v data %v, want only the Broker's [public]", ids, data)
			}
			// Nothing else follows it.
			conn := two
			done := make(chan string, 1)
			go func() { l, _ := conn.br.ReadString('\n'); done <- l }()
			select {
			case l := <-done:
				if strings.Contains(l, "private") {
					t.Fatalf("a replay carried another client's event: %q", l)
				}
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

// Several clients relay one feed through the Broker store: the log holds each
// event once and a reconnect replays each once, on every engine.
func TestBrokerReplayManyClientsOneFeed(t *testing.T) {
	const clients, events = 4, 3
	for _, cell := range replayCells(t) {
		t.Run(cell.name, func(t *testing.T) {
			ring := sse.NewRingBuffer(100)
			b := sse.NewBroker(sse.BrokerConfig{ReplayStore: ring})
			defer b.Close()
			addr, shutdown := startReplayServer(t, cell, replayHandler(b))
			defer shutdown()
			var streams []*replayStream
			for range clients {
				streams = append(streams, openReplay(t, cell, addr, ""))
			}
			waitSubscribers(t, b, clients)
			for i := range events {
				b.Publish(sse.Event{Data: "feed-" + strconv.Itoa(i)})
			}
			for _, s := range streams {
				if ids, _ := s.events(t, events); fmt.Sprint(ids) != "[1 2 3]" {
					t.Fatalf("ids %v, want [1 2 3]", ids)
				}
			}
			logged, err := ring.Since(context.Background(), "0")
			if err != nil || len(logged) != events {
				t.Fatalf("the log holds %d events (%v), want %d: one per event, not one per client", len(logged), err, events)
			}
			again := openReplay(t, cell, addr, "0")
			if ids, _ := again.events(t, events); fmt.Sprint(ids) != "[1 2 3]" {
				t.Fatalf("a reconnect from 0: ids %v, want [1 2 3]", ids)
			}
		})
	}
}
