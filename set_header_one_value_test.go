package celeris

import (
	"slices"
	"testing"
)

// SetHeader and SetHeaderTrust are documented to replace any existing value of
// the key: whatever the response held for it (one value, or several that
// AddHeader appended) is one value afterwards, in the place of the first, with
// the other headers in their order. Before, only the first match was replaced
// and a later AddHeader value of the same key still went out.

type setter func(c *Context, k, v string)

var setters = map[string]setter{
	"SetHeader":      func(c *Context, k, v string) { c.SetHeader(k, v) },
	"SetHeaderTrust": func(c *Context, k, v string) { c.SetHeaderTrust(k, v) },
}

func TestSetHeaderLeavesOneValue(t *testing.T) {
	type kv = [2]string
	cases := []struct {
		name string
		have []kv
		want []kv
	}{
		{"absent is appended", []kv{{"x-b", "1"}}, []kv{{"x-b", "1"}, {"x-a", "9"}}},
		{"empty list", nil, []kv{{"x-a", "9"}}},
		{"present once is replaced in place", []kv{{"x-b", "1"}, {"x-a", "1"}, {"x-c", "2"}}, []kv{{"x-b", "1"}, {"x-a", "9"}, {"x-c", "2"}}},
		{"present once, first", []kv{{"x-a", "1"}, {"x-b", "1"}}, []kv{{"x-a", "9"}, {"x-b", "1"}}},
		{"present once, last", []kv{{"x-b", "1"}, {"x-a", "1"}}, []kv{{"x-b", "1"}, {"x-a", "9"}}},
		{"duplicate at the end", []kv{{"x-a", "1"}, {"x-b", "1"}, {"x-a", "2"}}, []kv{{"x-a", "9"}, {"x-b", "1"}}},
		{"duplicates adjacent", []kv{{"x-a", "1"}, {"x-a", "2"}, {"x-a", "3"}}, []kv{{"x-a", "9"}}},
		{"duplicates in the middle", []kv{{"x-b", "1"}, {"x-a", "1"}, {"x-c", "2"}, {"x-a", "2"}, {"x-d", "3"}, {"x-a", "3"}, {"x-e", "4"}}, []kv{{"x-b", "1"}, {"x-a", "9"}, {"x-c", "2"}, {"x-d", "3"}, {"x-e", "4"}}},
		{"duplicates of another key are kept", []kv{{"x-a", "1"}, {"x-b", "1"}, {"x-b", "2"}, {"x-a", "2"}}, []kv{{"x-a", "9"}, {"x-b", "1"}, {"x-b", "2"}}},
	}
	for name, set := range setters {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				s, _ := newTestStream("GET", "/")
				defer s.Release()
				c := acquireContext(s)
				defer releaseContext(c)

				for _, h := range tc.have {
					c.AppendRespHeader(h[0], h[1])
				}
				set(c, "x-a", "9")
				if !slices.Equal(c.respHeaders, tc.want) {
					t.Fatalf("headers = %v, want %v", c.respHeaders, tc.want)
				}
				// The slots past the new end hold nothing: reset clears up to
				// len only, so a stale copy would pin whatever its strings
				// reference (a request buffer, on the native engines).
				full := c.respHeaders[:cap(c.respHeaders)]
				for i := len(c.respHeaders); i < len(tc.have); i++ {
					if full[i] != ([2]string{}) {
						t.Fatalf("slot %d past the end holds %v, want it cleared", i, full[i])
					}
				}
			})
		}
	}
}

// TestSetHeaderOnAddedValues is the reported case through the public methods:
// two AddHeader values and a SetHeader leave one.
func TestSetHeaderOnAddedValues(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.AddHeader("x-a", "1")
			c.AddHeader("x-a", "2")
			set(c, "x-a", "3")
			if want := [][2]string{{"x-a", "3"}}; !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// TestAddHeaderAfterSetHeaderStillAppends: the one value is not a lock; a
// later AddHeader adds a second one, and a later set makes it one again.
func TestAddHeaderAfterSetHeaderStillAppends(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.AddHeader("x-a", "1")
			set(c, "x-a", "2")
			c.AddHeader("x-a", "3")
			c.AddHeader("x-a", "4")
			if want := [][2]string{{"x-a", "2"}, {"x-a", "3"}, {"x-a", "4"}}; !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
			set(c, "x-a", "5")
			if want := [][2]string{{"x-a", "5"}}; !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers after the second set = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// TestSetHeaderSanitisedKeyReplacesLaterValues: SetHeader sanitises the key
// (lowercase, CR LF NUL stripped) before it looks for the key, so a mixed-case
// or CRLF-carrying key reaches the same entries AddHeader stored.
func TestSetHeaderSanitisedKeyReplacesLaterValues(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("X-A", "1")
	c.AddHeader("x-b", "b")
	c.AddHeader("x-\r\na", "2")
	c.SetHeader("X-A", "ok\r\nx-extra: 1")
	want := [][2]string{{"x-a", "okx-extra: 1"}, {"x-b", "b"}}
	if !slices.Equal(c.respHeaders, want) {
		t.Fatalf("headers = %v, want %v", c.respHeaders, want)
	}
}

// TestDelRespHeaderRemovesEveryValue: delRespHeader (the 416 path drops
// content-encoding with it) takes out every value of the key, not the first.
func TestDelRespHeaderRemovesEveryValue(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("content-encoding", "gzip")
	c.AddHeader("x-b", "b")
	c.AddHeader("content-encoding", "br")
	c.AddHeader("x-c", "c")
	c.delRespHeader("content-encoding")
	want := [][2]string{{"x-b", "b"}, {"x-c", "c"}}
	if !slices.Equal(c.respHeaders, want) {
		t.Fatalf("headers = %v, want %v", c.respHeaders, want)
	}
	for i := len(want); i < 4; i++ {
		if got := c.respHeaders[:4][i]; got != ([2]string{}) {
			t.Fatalf("slot %d past the end holds %v, want it cleared", i, got)
		}
	}
}

// BenchmarkSetHeaderPosition is SetHeader and SetHeaderTrust on a list of n
// headers for a key that is first in the list, last in it, or not there (the
// append case: the list is cut back to n after each call). "once" is a list
// built by the setters (a key set once, no AddHeader: the common case); "flagged"
// is the same list with its last header added by AddHeader, so the list is
// marked as possibly holding a duplicate, though it holds none. The code builds
// the lists through public methods only, so the same file measures main.
func BenchmarkSetHeaderPosition(b *testing.B) {
	keys := []string{"x-h00", "x-h01", "x-h02", "x-h03", "x-h04", "x-h05", "x-h06", "x-h07", "x-h08", "x-h09", "x-h10", "x-h11"}
	for _, n := range []int{4, 12} {
		for _, list := range []string{"once", "flagged"} {
			for _, pos := range []string{"first", "last", "absent"} {
				for _, name := range []string{"SetHeader", "SetHeaderTrust"} {
					set := setters[name]
					b.Run(name+"/"+list+"/"+pos+"/"+itoa(n), func(b *testing.B) {
						s, _ := newTestStream("GET", "/")
						defer s.Release()
						c := acquireContext(s)
						defer releaseContext(c)

						for _, k := range keys[:n-1] {
							c.SetHeader(k, "v")
						}
						if list == "flagged" {
							c.AddHeader(keys[n-1], "v")
						} else {
							c.SetHeader(keys[n-1], "v")
						}
						key := keys[0]
						switch pos {
						case "last":
							key = keys[n-1]
						case "absent":
							key = "x-absent"
						}
						b.ReportAllocs()
						for b.Loop() {
							c.respHeaders = c.respHeaders[:n]
							set(c, key, "w")
						}
					})
				}
			}
		}
	}
}

// respMulti marks a list that may hold a duplicate, and only such a list takes
// the slow way after the first match. Each way a duplicate can enter the list
// sets it, and a set then leaves one value.
func TestSetHeaderAfterEachWayInWhichADuplicateEnters(t *testing.T) {
	enter := map[string]func(c *Context){
		"AddHeader": func(c *Context) {
			c.AddHeader("x-a", "1")
			c.AddHeader("x-b", "b")
			c.AddHeader("x-a", "2")
		},
		"AppendRespHeader": func(c *Context) {
			c.AppendRespHeader("x-a", "1")
			c.AppendRespHeader("x-b", "b")
			c.AppendRespHeader("x-a", "2")
		},
		"SetResponseHeaders": func(c *Context) {
			c.SetResponseHeaders([][2]string{{"x-a", "1"}, {"x-b", "b"}, {"x-a", "2"}})
		},
		"SetResponseHeaders over a set list": func(c *Context) {
			c.SetHeader("x-z", "z")
			c.SetResponseHeaders([][2]string{{"x-a", "1"}, {"x-b", "b"}, {"x-a", "2"}})
		},
		"varyOn": func(c *Context) {
			c.SetHeader("vary", "accept-encoding")
			c.SetHeader("x-b", "b")
			c.varyOn("origin")
		},
	}
	for way, add := range enter {
		for name, set := range setters {
			t.Run(way+"/"+name, func(t *testing.T) {
				s, _ := newTestStream("GET", "/")
				defer s.Release()
				c := acquireContext(s)
				defer releaseContext(c)

				add(c)
				if !c.respMulti {
					t.Fatal("respMulti is not set after a duplicate entered the list")
				}
				key := "x-a"
				if way == "varyOn" {
					key = "vary"
				}
				set(c, key, "9")
				n := 0
				for _, h := range c.respHeaders {
					if h[0] == key {
						n++
						if h[1] != "9" {
							t.Fatalf("%s = %q, want 9", key, h[1])
						}
					}
				}
				if n != 1 {
					t.Fatalf("%d entries for %s after the set, want 1: %v", n, key, c.respHeaders)
				}
			})
		}
	}
}

// A list built only by the setters never holds a duplicate, so it is not marked,
// and a set that finds its key leaves the list as it is apart from the value.
func TestSetHeaderOnListBuiltBySettersIsNotMarked(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.SetHeader("x-a", "1")
			c.SetHeaderTrust("x-b", "b")
			c.SetHeader("x-c", "c")
			set(c, "x-a", "2")
			set(c, "x-b", "3")
			set(c, "x-c", "4")
			if c.respMulti {
				t.Fatal("respMulti set by the setters")
			}
			want := [][2]string{{"x-a", "2"}, {"x-b", "3"}, {"x-c", "4"}}
			if !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// A different key added by AddHeader marks the list; the set that follows finds
// no duplicate and changes nothing but the value.
func TestSetHeaderAfterAddOfAnotherKey(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.SetHeader("x-a", "1")
			c.SetHeader("x-b", "b")
			c.AddHeader("x-c", "c")
			set(c, "x-a", "2")
			want := [][2]string{{"x-a", "2"}, {"x-b", "b"}, {"x-c", "c"}}
			if !slices.Equal(c.respHeaders, want) {
				t.Fatalf("headers = %v, want %v", c.respHeaders, want)
			}
		})
	}
}

// reset clears the mark: a pooled Context that held a duplicate in one request
// does not carry the slow way into the next, and a duplicate added in the next
// request marks it again.
func TestRespMultiClearedOnReset(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("x-a", "1")
	if !c.respMulti {
		t.Fatal("AddHeader did not mark the list")
	}
	c.reset()
	if c.respMulti {
		t.Fatal("reset left the mark")
	}
	c.AddHeader("x-a", "1")
	c.AddHeader("x-a", "2")
	c.SetHeader("x-a", "3")
	if want := [][2]string{{"x-a", "3"}}; !slices.Equal(c.respHeaders, want) {
		t.Fatalf("headers after reuse = %v, want %v", c.respHeaders, want)
	}
}
