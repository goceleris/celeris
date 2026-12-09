package std

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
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

// attrs1651 keeps each record's string attributes.
type attrs1651 struct {
	got []map[string]string
}

func (h *attrs1651) Enabled(context.Context, slog.Level) bool { return true }
func (h *attrs1651) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *attrs1651) WithGroup(string) slog.Handler            { return h }
func (h *attrs1651) Handle(_ context.Context, r slog.Record) error {
	m := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.String(); return true })
	h.got = append(h.got, m)
	return nil
}

// TestCallbackPanicLogsTheErrorText1651: a callback that panics with an error
// is logged with the error's Error text, as before celeris#1651 (not fmt's
// Format text), one with a non-error as fmt prints it, and one that cannot be
// printed with its type.
func TestCallbackPanicLogsTheErrorText1651(t *testing.T) {
	if fmt.Sprint(formatterError1651{}) != "the Format text" {
		t.Fatal("premise: fmt must print the Format text for formatterError1651")
	}
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"Formatter error", formatterError1651{}, "the Error text"},
		{"string", "boom", "boom"},
		{"unprintable", &unprintable1651{}, "panic value of type *std.unprintable1651 (its Error, String or Format method panicked)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &attrs1651{}
			e := &Engine{logger: slog.New(h)}
			e.safeCallback(func(string) { panic(tc.v) }, "127.0.0.1:1")
			if len(h.got) != 1 || h.got[0]["msg"] != "callback panic" {
				t.Fatalf("records = %v, want one \"callback panic\"", h.got)
			}
			if got := h.got[0]["error"]; got != tc.want {
				t.Errorf("error attribute = %q, want %q", got, tc.want)
			}
		})
	}
}
