package session

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// celeris#1575: the copy of the session a Context.Copy holds is private and
// never saved. A call on it that would change it panics, with the copy's own
// message: Save, Destroy and Regenerate before they change anything; Set,
// SetIdleTimeout, Clear, Reset and Delete of a key it holds after the copy's
// own data was written (the refusal is in the branches a live session never
// takes, so no live mutator tests for it). A Delete of a key it does not hold
// changes nothing and does not panic. Whatever is tried on the copy, the live
// session and the store are unchanged. The readers (Get, GetString, GetInt,
// GetBool, GetFloat64, ID, IsFresh, Keys, Len) work on the copy.
func TestEveryMutatorPanicsOnACopiedSession1575(t *testing.T) {
	type live struct {
		id                            string
		data                          map[string]any
		idle                          time.Duration
		modified, hooked, destroyed   bool
		fresh, readOnly, copySnapshot bool
	}
	takeLive := func(s *Session) live {
		return live{s.id, maps.Clone(s.data), s.idleOverride, s.modified, s.hooked, s.destroyed, s.fresh, s.readOnly, s.copySnapshot}
	}
	same := func(a, b live) bool {
		return a.id == b.id && maps.Equal(a.data, b.data) && a.idle == b.idle && a.modified == b.modified &&
			a.hooked == b.hooked && a.destroyed == b.destroyed && a.fresh == b.fresh && a.readOnly == b.readOnly && a.copySnapshot == b.copySnapshot
	}
	// copyIntact: nothing of the copy changed.
	intact := func(t *testing.T, snap *Session) {
		t.Helper()
		if snap.GetString("user") != "owner-1" || snap.GetInt("n") != 3 || snap.Len() != 2 || len(snap.Keys()) != 2 || snap.destroyed {
			t.Fatalf("the copy changed: user %q n %d len %d", snap.GetString("user"), snap.GetInt("n"), snap.Len())
		}
	}
	cases := []struct {
		name   string
		call   func(s *Session)
		panics bool
		after  func(t *testing.T, snap *Session) // the copy's own state after the call
	}{
		{"Set", func(s *Session) { s.Set("user", "changed") }, true, func(t *testing.T, snap *Session) {
			if snap.GetString("user") != "changed" {
				t.Fatalf("Set did not write the copy's own data first: %q", snap.GetString("user"))
			}
		}},
		{"Delete", func(s *Session) { s.Delete("user") }, true, func(t *testing.T, snap *Session) {
			if _, ok := snap.Get("user"); ok {
				t.Fatal("Delete of a held key did not write the copy's own data first")
			}
		}},
		{"Clear", func(s *Session) { s.Clear() }, true, func(t *testing.T, snap *Session) {
			if snap.Len() != 0 {
				t.Fatalf("Clear did not write the copy's own data first: len %d", snap.Len())
			}
		}},
		{"SetIdleTimeout", func(s *Session) { s.SetIdleTimeout(time.Minute) }, true, func(t *testing.T, snap *Session) {
			if snap.idleOverride != time.Minute {
				t.Fatalf("SetIdleTimeout did not write the copy's own field first: %v", snap.idleOverride)
			}
		}},
		{"Reset", func(s *Session) { _ = s.Reset() }, true, func(t *testing.T, snap *Session) {
			if snap.Len() != 0 {
				t.Fatalf("Reset (its Clear) did not write the copy's own data first: len %d", snap.Len())
			}
		}},
		{"Save", func(s *Session) { _ = s.Save() }, true, intact},
		{"Destroy", func(s *Session) { _ = s.Destroy() }, true, intact},
		{"Regenerate", func(s *Session) { _ = s.Regenerate() }, true, intact},
		{"DeleteOfAnAbsentKey", func(s *Session) { s.Delete("absent") }, false, intact},
		// The reserved key returns before anything is written: no panic, no change.
		{"SetOfTheReservedKey", func(s *Session) { s.Set(absExpKey, 1) }, false, intact},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kv := NewMemoryStore()
			h := NewHandler(Config{Store: kv, Extractor: HeaderExtractor("x-session")})
			var id string
			var msg string
			var panicked bool
			var snap *Session
			var liveBefore, liveAfter live
			c, _ := celeristest.NewContext("GET", "/", celeristest.WithHandlers(h.Middleware(), func(c *celeris.Context) error {
				s := FromContext(c)
				s.Set("user", "owner-1")
				s.Set("n", 3)
				id = s.ID()
				cp := c.Copy()
				v, _ := cp.Get(ContextKey)
				snap = v.(*Session)
				if snap == s {
					t.Fatal("the copy holds the live session")
				}
				liveBefore = takeLive(s)
				func() {
					defer func() {
						if p := recover(); p != nil {
							panicked, msg = true, fmt.Sprint(p)
						}
					}()
					tc.call(snap)
				}()
				liveAfter = takeLive(s)
				return c.NoContent(204)
			}))
			if err := c.Next(); err != nil {
				t.Fatal(err)
			}
			celeristest.ReleaseContext(c)
			if panicked != tc.panics {
				t.Fatalf("%s on the copy: panicked %v (%q), want %v", tc.name, panicked, msg, tc.panics)
			}
			if tc.panics {
				want := "session: " + tc.name + " called on a read-only copy of the session taken by Context.Copy; to change the session, do it before the handler returns, or through Detach"
				if msg != want {
					t.Fatalf("%s on the copy: panic %q, want %q", tc.name, msg, want)
				}
			}
			tc.after(t, snap)
			if !same(liveBefore, liveAfter) {
				t.Fatalf("the live session changed by %s on the copy: before %+v, after %+v", tc.name, liveBefore, liveAfter)
			}
			// What the live request saved is what it set, nothing of the copy's change.
			saved, err := h.GetByID(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if saved.GetString("user") != "owner-1" || saved.GetInt("n") != 3 || saved.Len() != 2 {
				t.Fatalf("the store holds the copy's change after %s: user %q n %d len %d", tc.name, saved.GetString("user"), saved.GetInt("n"), saved.Len())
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
