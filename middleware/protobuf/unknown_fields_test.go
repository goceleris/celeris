package protobuf

import (
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// bodyWithUnknownField is a wrapperspb.StringValue with value v (field 1)
// followed by a field the message does not define (field 99, a varint).
func bodyWithUnknownField(v string) []byte {
	b := protowire.AppendTag(nil, 1, protowire.BytesType)
	b = protowire.AppendString(b, v)
	b = protowire.AppendTag(b, 99, protowire.VarintType)
	return protowire.AppendVarint(b, 7)
}

// onlyUnknownField is a body that holds a field the message does not define
// and nothing else.
func onlyUnknownField() []byte {
	b := protowire.AppendTag(nil, 99, protowire.VarintType)
	return protowire.AppendVarint(b, 7)
}

// bindThrough runs a POST with body through mw and a handler that binds it
// with the Helper into out, and returns what Bind returned.
func bindThrough(t *testing.T, mw celeris.HandlerFunc, body []byte, out proto.Message) error {
	t.Helper()
	var bindErr error
	handler := func(c *celeris.Context) error {
		bindErr = FromContext(c).Bind(out)
		return c.NoContent(200)
	}
	opts := []celeristest.Option{
		celeristest.WithBody(body),
		celeristest.WithContentType(ContentType),
	}
	if mw != nil {
		opts = append(opts, celeristest.WithHandlers(mw, handler))
	} else {
		opts = append(opts, celeristest.WithHandlers(handler))
	}
	ctx, _ := celeristest.NewContextT(t, "POST", "/test", opts...)
	if err := ctx.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	return bindErr
}

// A Config that leaves KeepUnknownFields false keeps the default: unknown
// fields in the body are discarded, whatever else the Config sets, including
// a zero UnmarshalOptions (which used to keep them).
func TestBindDiscardsUnknownFieldsByDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		mw   celeris.HandlerFunc
	}{
		{"no middleware", nil},
		{"New()", New()},
		{"empty Config", New(Config{})},
		{"only MarshalOptions", New(Config{MarshalOptions: proto.MarshalOptions{Deterministic: true}})},
		{"zero UnmarshalOptions", New(Config{UnmarshalOptions: proto.UnmarshalOptions{}})},
		{"only another UnmarshalOptions field", New(Config{UnmarshalOptions: proto.UnmarshalOptions{RecursionLimit: 50}})},
		{"DiscardUnknown false is not enough on its own", New(Config{UnmarshalOptions: proto.UnmarshalOptions{DiscardUnknown: false, AllowPartial: true}})},
		{"DiscardUnknown true", New(Config{UnmarshalOptions: proto.UnmarshalOptions{DiscardUnknown: true}})},
		{"KeepUnknownFields false", New(Config{KeepUnknownFields: false})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out wrapperspb.StringValue
			if err := bindThrough(t, tc.mw, bodyWithUnknownField("kept"), &out); err != nil {
				t.Fatalf("Bind with an unknown field: %v, want nil", err)
			}
			if out.GetValue() != "kept" {
				t.Errorf("value = %q, want kept", out.GetValue())
			}
			if n := len(out.ProtoReflect().GetUnknown()); n != 0 {
				t.Errorf("%d bytes of unknown fields kept, want none", n)
			}
		})
	}
}

// KeepUnknownFields true uses UnmarshalOptions exactly as given: with
// DiscardUnknown false the unknown fields stay in the message and are written
// out again when it is marshaled; with DiscardUnknown true they are dropped.
// Neither is an error.
func TestBindKeepUnknownFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opts     proto.UnmarshalOptions
		wantKept bool
	}{
		{"zero UnmarshalOptions keeps", proto.UnmarshalOptions{}, true},
		{"DiscardUnknown false keeps", proto.UnmarshalOptions{DiscardUnknown: false, AllowPartial: true}, true},
		{"DiscardUnknown true as given discards", proto.UnmarshalOptions{DiscardUnknown: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out wrapperspb.StringValue
			mw := New(Config{KeepUnknownFields: true, UnmarshalOptions: tc.opts})
			if err := bindThrough(t, mw, bodyWithUnknownField("given"), &out); err != nil {
				t.Fatalf("Bind = %v, want nil", err)
			}
			if out.GetValue() != "given" {
				t.Errorf("value = %q, want given", out.GetValue())
			}
			kept := len(out.ProtoReflect().GetUnknown()) > 0
			if kept != tc.wantKept {
				t.Errorf("unknown fields kept = %v, want %v", kept, tc.wantKept)
			}
			again, err := proto.Marshal(&out)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := proto.Marshal(wrapperspb.String("given"))
			if err != nil {
				t.Fatal(err)
			}
			if wasKept := len(again) > len(plain); wasKept != tc.wantKept {
				t.Errorf("unknown fields written out again = %v, want %v", wasKept, tc.wantKept)
			}
		})
	}
}

// A body that holds unknown fields is never an error on the binary wire
// format, whichever way KeepUnknownFields is set.
func TestUnknownFieldsAreNeverAnError(t *testing.T) {
	for _, keep := range []bool{false, true} {
		for _, discard := range []bool{false, true} {
			var out wrapperspb.StringValue
			mw := New(Config{KeepUnknownFields: keep, UnmarshalOptions: proto.UnmarshalOptions{DiscardUnknown: discard}})
			if err := bindThrough(t, mw, bodyWithUnknownField("x"), &out); err != nil {
				t.Errorf("KeepUnknownFields %v, DiscardUnknown %v: Bind = %v, want nil", keep, discard, err)
			}
		}
	}
}

// The other UnmarshalOptions fields apply in both modes: Merge keeps what v
// held before when the body does not set it.
func TestBindOtherUnmarshalOptionsApply(t *testing.T) {
	for _, keep := range []bool{false, true} {
		cfg := Config{
			KeepUnknownFields: keep,
			UnmarshalOptions:  proto.UnmarshalOptions{Merge: true},
		}
		out := wrapperspb.String("before")
		if err := bindThrough(t, New(cfg), onlyUnknownField(), out); err != nil {
			t.Fatalf("keep=%v: Bind = %v, want nil", keep, err)
		}
		if out.GetValue() != "before" {
			t.Errorf("keep=%v: value = %q, want before (Merge)", keep, out.GetValue())
		}
	}
	// Without Merge the message is reset first.
	out := wrapperspb.String("before")
	if err := bindThrough(t, New(Config{}), onlyUnknownField(), out); err != nil {
		t.Fatalf("Bind = %v, want nil", err)
	}
	if out.GetValue() != "" {
		t.Errorf("value = %q, want empty (no Merge)", out.GetValue())
	}
}

// The package-level binders discard unknown fields and are not changed.
func TestPackageLevelBindersDiscardUnknownFields(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/test",
		celeristest.WithBody(bodyWithUnknownField("pkg")),
		celeristest.WithContentType(ContentType))
	var out wrapperspb.StringValue
	if err := Bind(ctx, &out); err != nil {
		t.Fatalf("Bind = %v, want nil", err)
	}
	if out.GetValue() != "pkg" {
		t.Errorf("value = %q, want pkg", out.GetValue())
	}
	if n := len(out.ProtoReflect().GetUnknown()); n != 0 {
		t.Errorf("%d bytes of unknown fields kept, want none", n)
	}
}

func TestApplyDefaultsUnmarshal(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   Config
		want bool // DiscardUnknown after applyDefaults
	}{
		{"zero Config", Config{}, true},
		{"zero UnmarshalOptions", Config{UnmarshalOptions: proto.UnmarshalOptions{}}, true},
		{"DiscardUnknown true", Config{UnmarshalOptions: proto.UnmarshalOptions{DiscardUnknown: true}}, true},
		{"another field set", Config{UnmarshalOptions: proto.UnmarshalOptions{Merge: true}}, true},
		{"keep, zero options", Config{KeepUnknownFields: true}, false},
		{"keep, DiscardUnknown true as given", Config{KeepUnknownFields: true, UnmarshalOptions: proto.UnmarshalOptions{DiscardUnknown: true}}, true},
	} {
		if got := applyDefaults(tc.in).UnmarshalOptions.DiscardUnknown; got != tc.want {
			t.Errorf("%s: DiscardUnknown = %v, want %v", tc.name, got, tc.want)
		}
	}
	// applyDefaults does not touch the options it does not own.
	cfg := applyDefaults(Config{UnmarshalOptions: proto.UnmarshalOptions{Merge: true, RecursionLimit: 9}})
	if !cfg.UnmarshalOptions.Merge || cfg.UnmarshalOptions.RecursionLimit != 9 {
		t.Errorf("other options changed: %+v", cfg.UnmarshalOptions)
	}
}
