package session

import (
	"encoding/json"
	"math"
	"testing"
)

type (
	namedInt    int
	namedString string
	namedFloat  float64
	namedBool   bool
)

func TestGetIntConversions(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want int
	}{
		{"int", 5, 5},
		{"int8", int8(-5), -5},
		{"int16", int16(5), 5},
		{"int32", int32(5), 5},
		{"int64", int64(5), 5},
		{"uint", uint(5), 5},
		{"uint8", uint8(5), 5},
		{"uint16", uint16(5), 5},
		{"uint32", uint32(5), 5},
		{"uint64", uint64(5), 5},
		{"float32", float32(5), 5},
		{"float64", float64(5), 5},
		{"float64 negative", float64(-5), -5},
		{"float64 negative zero", math.Copysign(0, -1), 0},
		{"float64 exact 2^53", float64(1 << 53), 1 << 53},
		{"json.Number int", json.Number("5"), 5},
		{"json.Number exponent", json.Number("1e3"), 1000},
		{"json.Number whole float", json.Number("5.0"), 5},
		{"json.Number fraction", json.Number("5.5"), 0},
		{"json.Number text", json.Number("x"), 0},
		{"json.Number overflow", json.Number("1e30"), 0},
		{"named int", namedInt(5), 5},
		{"named float", namedFloat(5), 5},
		{"float64 fraction", 1.5, 0},
		{"float64 small fraction", 0.4, 0},
		{"float64 negative fraction", -1.5, 0},
		{"float32 fraction", float32(2.5), 0},
		{"float64 NaN", math.NaN(), 0},
		{"float64 +Inf", math.Inf(1), 0},
		{"float64 -Inf", math.Inf(-1), 0},
		{"float64 1e19", 1e19, 0},
		{"float64 2^63", 0x1p63, 0},
		{"float64 -1e19", -1e19, 0},
		{"uint64 max", uint64(math.MaxUint64), 0},
		{"uint64 above MaxInt", uint64(math.MaxInt) + 1, 0},
		{"string number", "5", 0},
		{"string", "text", 0},
		{"bool", true, 0},
		{"nil", nil, 0},
		{"slice", []int{5}, 0},
		{"map", map[string]any{"a": 1}, 0},
	}
	for _, c := range cases {
		s := &Session{data: map[string]any{"k": c.v}}
		if got := s.GetInt("k"); got != c.want {
			t.Errorf("%s: GetInt = %d, want %d", c.name, got, c.want)
		}
	}
	// The largest and smallest values that fit.
	s := &Session{data: map[string]any{"max": math.MaxInt, "min": math.MinInt, "minf": -0x1p63}}
	if s.GetInt("max") != math.MaxInt || s.GetInt("min") != math.MinInt {
		t.Error("GetInt of math.MaxInt and math.MinInt")
	}
	if got := s.GetInt("minf"); got != math.MinInt {
		t.Errorf("GetInt(-2^63 as float64) = %d, want math.MinInt", got)
	}
}

func TestGetFloat64Conversions(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want float64
	}{
		{"float64", 2.5, 2.5},
		{"float32", float32(2.5), 2.5},
		{"int", 7, 7},
		{"int8", int8(-7), -7},
		{"int16", int16(7), 7},
		{"int32", int32(7), 7},
		{"int64", int64(7), 7},
		{"uint", uint(7), 7},
		{"uint8", uint8(7), 7},
		{"uint16", uint16(7), 7},
		{"uint32", uint32(7), 7},
		{"uint64", uint64(7), 7},
		{"json.Number", json.Number("2.5"), 2.5},
		{"json.Number text", json.Number("x"), 0},
		{"named float", namedFloat(2.5), 2.5},
		{"named int", namedInt(7), 7},
		{"string number", "2.5", 0},
		{"bool", true, 0},
		{"nil", nil, 0},
	}
	for _, c := range cases {
		s := &Session{data: map[string]any{"k": c.v}}
		if got := s.GetFloat64("k"); got != c.want {
			t.Errorf("%s: GetFloat64 = %v, want %v", c.name, got, c.want)
		}
	}
	s := &Session{data: map[string]any{}}
	if s.GetFloat64("missing") != 0 {
		t.Error("GetFloat64 of a missing key")
	}
}

func TestGetStringBoolNamedTypes(t *testing.T) {
	s := &Session{data: map[string]any{
		"s": namedString("x"), "n": json.Number("5"), "i": 5, "nb": namedBool(true), "b": true, "str": "true",
	}}
	if got := s.GetString("s"); got != "x" {
		t.Errorf("GetString(named string) = %q", got)
	}
	if got := s.GetString("n"); got != "" {
		t.Errorf("GetString(json.Number) = %q, want empty", got)
	}
	if got := s.GetString("i"); got != "" {
		t.Errorf("GetString(int) = %q, want empty", got)
	}
	if !s.GetBool("nb") || !s.GetBool("b") {
		t.Error("GetBool of a bool and a named bool")
	}
	if s.GetBool("str") || s.GetBool("i") || s.GetBool("missing") {
		t.Error("GetBool true for a string, an int or a missing key")
	}
}

func TestTypedGettersDoNotAllocate(t *testing.T) {
	s := &Session{data: map[string]any{"i": 5, "f": 2.0, "s": "x", "b": true, "j": float64(7)}}
	var sink int
	allocs := testing.AllocsPerRun(100, func() {
		sink += s.GetInt("i") + s.GetInt("j") + int(s.GetFloat64("f")) + len(s.GetString("s"))
		if s.GetBool("b") {
			sink++
		}
	})
	if allocs != 0 {
		t.Errorf("typed getters allocate %v times per run", allocs)
	}
	_ = sink
}
