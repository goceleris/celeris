package session

import (
	"fmt"
	"sync"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// celeris#1575: a Copy holds a read-only snapshot of the session, not the
// pooled Session or its pooled data map. Request 1 sets its user and takes a
// Copy; then other identities go through the same middleware, drawing the
// session pools, while a goroutine keeps reading the copy (under -race). It
// reads request 1's session every time, and a change made through the
// snapshot is not saved.
func TestCopyHoldsASnapshotOfItsSessionWhileThePoolsServeOthers1575(t *testing.T) {
	kv := NewMemoryStore()
	mw := New(Config{Store: kv, Extractor: HeaderExtractor("x-session")})
	run := func(h celeris.HandlerFunc) {
		c, _ := celeristest.NewContext("GET", "/", celeristest.WithHandlers(mw, h))
		if err := c.Next(); err != nil {
			t.Error(err)
		}
		celeristest.ReleaseContext(c)
	}
	var cp *celeris.RequestCopy
	var orig *Session
	var id string
	run(func(c *celeris.Context) error {
		orig = FromContext(c)
		orig.Set("user", "owner-1")
		id = orig.ID() + ""
		cp = c.Copy()
		return c.NoContent(204)
	})
	sv, _ := cp.Get(ContextKey)
	snap, _ := sv.(*Session)
	if snap == nil || snap == orig {
		t.Fatalf("the copy holds %v, want a snapshot that is not the pooled session", sv)
	}
	stop := make(chan struct{})
	var bad []string
	var mu sync.Mutex
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if snap.GetString("user") != "owner-1" || snap.ID() != id {
				mu.Lock()
				bad = append(bad, fmt.Sprintf("user %q id %q", snap.GetString("user"), snap.ID()))
				mu.Unlock()
				return
			}
		}
	})
	var churn sync.WaitGroup
	for g := range 4 {
		churn.Go(func() {
			for i := range 200 {
				run(func(c *celeris.Context) error {
					FromContext(c).Set("user", fmt.Sprintf("other-%d-%d", g, i))
					return c.NoContent(204)
				})
			}
		})
	}
	churn.Wait()
	close(stop)
	reader.Wait()
	if len(bad) > 0 {
		t.Fatalf("the copy read another request's session: %v", bad[0])
	}
	// A change through the copy panics, after the copy's own data was
	// written (TestEveryMutatorPanicsOnACopiedSession1575 has each method),
	// and the store keeps request 1's data.
	func() {
		defer func() { _ = recover() }()
		snap.Set("user", "changed")
		t.Error("Set on the copy did not panic")
	}()
	if snap.GetString("user") != "changed" {
		t.Fatalf("the copy holds %q after a refused Set, want its own data written first", snap.GetString("user"))
	}
	raw, err := kv.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if want := `"user":"owner-1"`; !containsSub(string(raw), want) {
		t.Fatalf("the store holds %s, want it to keep %s", raw, want)
	}
}

func containsSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
