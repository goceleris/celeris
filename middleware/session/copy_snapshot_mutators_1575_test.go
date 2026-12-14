package session

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// celeris#1575: the read-only copy of the session a Context.Copy holds. Every
// exported method that would change a Session panics on it, with the copy's
// own message, BEFORE it changes anything: one subtest per method of the
// type's method set that writes (Set, Delete, Clear, SetIdleTimeout, Save,
// Destroy, Regenerate, Reset). The readers (Get, GetString, GetInt, GetBool,
// GetFloat64, ID, IsFresh, Keys, Len) work on it.
func TestEveryMutatorPanicsOnACopiedSessionBeforeChangingIt1575(t *testing.T) {
	mutators := map[string]func(s *Session){
		"Set":            func(s *Session) { s.Set("user", "changed") },
		"Delete":         func(s *Session) { s.Delete("user") },
		"Clear":          func(s *Session) { s.Clear() },
		"SetIdleTimeout": func(s *Session) { s.SetIdleTimeout(time.Minute) },
		"Save":           func(s *Session) { _ = s.Save() },
		"Destroy":        func(s *Session) { _ = s.Destroy() },
		"Regenerate":     func(s *Session) { _ = s.Regenerate() },
		"Reset":          func(s *Session) { _ = s.Reset() },
	}
	for name, mutate := range mutators {
		t.Run(name, func(t *testing.T) {
			kv := NewMemoryStore()
			mw := New(Config{Store: kv, Extractor: HeaderExtractor("x-session")})
			var cp *celeris.RequestCopy
			c, _ := celeristest.NewContext("GET", "/", celeristest.WithHandlers(mw, func(c *celeris.Context) error {
				s := FromContext(c)
				s.Set("user", "owner-1")
				s.Set("n", 3)
				cp = c.Copy()
				return c.NoContent(204)
			}))
			if err := c.Next(); err != nil {
				t.Fatal(err)
			}
			celeristest.ReleaseContext(c)
			v, _ := cp.Get(ContextKey)
			snap := v.(*Session)
			type state struct {
				id                           string
				data                         map[string]any
				idle                         time.Duration
				modified, destroyed, freshly bool
			}
			take := func() state {
				return state{snap.id, maps.Clone(snap.data), snap.idleOverride, snap.modified, snap.destroyed, snap.fresh}
			}
			before := take()
			var msg string
			func() {
				defer func() {
					if p := recover(); p != nil {
						msg = fmt.Sprint(p)
					}
				}()
				mutate(snap)
			}()
			want := "session: " + name + " called on a read-only copy of the session taken by Context.Copy; to change the session, do it before the handler returns, or through Detach"
			if msg != want {
				t.Fatalf("%s on the copy: panic %q, want %q", name, msg, want)
			}
			after := take()
			if after.id != before.id || !maps.Equal(after.data, before.data) || after.idle != before.idle ||
				after.modified != before.modified || after.destroyed != before.destroyed || after.freshly != before.freshly {
				t.Fatalf("%s changed the copy before it panicked: before %+v, after %+v", name, before, after)
			}
			if snap.GetString("user") != "owner-1" || snap.GetInt("n") != 3 || snap.Len() != 2 || len(snap.Keys()) != 2 {
				t.Fatalf("a reader of the copy is wrong after %s: user %q n %d len %d", name, snap.GetString("user"), snap.GetInt("n"), snap.Len())
			}
		})
	}
}

// GetByID's read-only session keeps the behaviour it shipped with: Save,
// Destroy and Regenerate panic with its own message, and Set changes the
// returned session (nothing is saved). The copy's flag is separate.
func TestGetByIDSessionKeepsItsOwnBehaviour1575(t *testing.T) {
	kv := NewMemoryStore()
	h := NewHandler(Config{Store: kv, Extractor: HeaderExtractor("x-session")})
	var id string
	c, _ := celeristest.NewContext("GET", "/", celeristest.WithHandlers(h.Middleware(), func(c *celeris.Context) error {
		s := FromContext(c)
		s.Set("user", "owner-1")
		id = s.ID() + ""
		return c.NoContent(204)
	}))
	if err := c.Next(); err != nil {
		t.Fatal(err)
	}
	celeristest.ReleaseContext(c)
	s, err := h.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if s.copySnapshot {
		t.Fatal("GetByID's session carries the copy's flag")
	}
	s.Set("user", "changed")
	if s.GetString("user") != "changed" {
		t.Fatalf("Set on a GetByID session: %q, want the change applied to it", s.GetString("user"))
	}
	for name, call := range map[string]func(){
		"Save":       func() { _ = s.Save() },
		"Destroy":    func() { _ = s.Destroy() },
		"Regenerate": func() { _ = s.Regenerate() },
	} {
		var msg string
		func() {
			defer func() {
				if p := recover(); p != nil {
					msg = fmt.Sprint(p)
				}
			}()
			call()
		}()
		if want := "session: " + name + " called on a read-only session returned by GetByID; use the middleware pipeline for writes"; msg != want {
			t.Errorf("%s on a GetByID session: panic %q, want %q", name, msg, want)
		}
	}
}
