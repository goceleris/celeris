package cache

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/middleware/store"
)

// formatterError1651 is an error whose Format prints something other than its
// Error. On main the record carried the raw value, which slog's handlers print
// by its Error method.
type formatterError1651 struct{}

func (formatterError1651) Error() string              { return "the Error text" }
func (formatterError1651) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("the Format text")) }

// unprintable1651's Error panics with the value itself (celeris#1651).
type unprintable1651 struct{}

func (u *unprintable1651) Error() string { panic(u) }

// panicAttr1651 is a slog handler that sends each record's "panic" attribute.
type panicAttr1651 struct{ ch chan string }

func (h panicAttr1651) Enabled(context.Context, slog.Level) bool { return true }
func (h panicAttr1651) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h panicAttr1651) WithGroup(string) slog.Handler            { return h }
func (h panicAttr1651) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "panic" {
			h.ch <- a.Value.String()
		}
		return true
	})
	return nil
}

// lateValueStore1651's Set ignores its context, waits for release and then
// panics with v.
type lateValueStore1651 struct {
	store.KV
	v        any
	release  chan struct{}
	finished chan struct{}
	once     sync.Once
}

func (s *lateValueStore1651) Set(context.Context, string, []byte, time.Duration) error {
	defer s.once.Do(func() { close(s.finished) })
	<-s.release
	panic(s.v)
}

// TestSetTimeoutPanicLogsTheErrorText1651: a Set given up on that panics with
// an error is logged with the error's Error text, as before celeris#1651 (not
// fmt's Format text), one with a non-error as fmt prints it, and one that
// cannot be printed with its type, without ending the process.
func TestSetTimeoutPanicLogsTheErrorText1651(t *testing.T) {
	if fmt.Sprint(formatterError1651{}) != "the Format text" {
		t.Fatal("premise: fmt must print the Format text for formatterError1651")
	}
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"Formatter error", formatterError1651{}, "the Error text"},
		{"string", "late boom", "late boom"},
		{"unprintable", &unprintable1651{}, "panic value of type *cache.unprintable1651 (its Error, String or Format method panicked)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan string, 1)
			prev := slog.Default()
			slog.SetDefault(slog.New(panicAttr1651{ch: ch}))
			t.Cleanup(func() { slog.SetDefault(prev) })
			kv := &lateValueStore1651{KV: store.NewMemoryKV(), v: tc.v, release: make(chan struct{}), finished: make(chan struct{})}
			if !boundedSet(context.Background(), kv, "k", []byte("v"), time.Minute, 20*time.Millisecond) {
				t.Fatal("boundedSet did not give up on the Set at the bound")
			}
			close(kv.release)
			select {
			case got := <-ch:
				if got != tc.want {
					t.Errorf("panic attribute = %q, want %q", got, tc.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("no record for the late panic")
			}
			<-kv.finished
		})
	}
}
