package session

import (
	"encoding/json"
	"math"
	"reflect"
)

// The typed getters read a value that was stored by [Session.Set] in this
// request, or loaded from the store, where the default encoding is JSON and
// every number comes back as float64. The helpers below accept every numeric
// type a value can have in either place, so a getter does not depend on
// whether a save and load happened in between.

// intFromFloat converts f to an int when f is a whole number in range.
func intFromFloat(f float64) (int, bool) {
	// f != Trunc(f) is also true for NaN. The bounds are exact powers of two:
	// float64(math.MaxInt64) rounds up to 2^63 and would let 2^63 through.
	if f != math.Trunc(f) || f < -0x1p63 || f >= 0x1p63 {
		return 0, false
	}
	return intFromInt64(int64(f))
}

// intFromInt64 converts n to an int, failing where int is 32 bits wide and n
// does not fit. The value is 0 whenever the result is false.
func intFromInt64(n int64) (int, bool) {
	i := int(n)
	if int64(i) != n {
		return 0, false
	}
	return i, true
}

// intFromUint64 converts n to an int when n does not exceed math.MaxInt.
func intFromUint64(n uint64) (int, bool) {
	if n > uint64(math.MaxInt) {
		return 0, false
	}
	return int(n), true
}

// toInt reports v as an int, and 0 with false when it is not one. It accepts
// every integer type, float32 and float64 holding a whole number in range,
// json.Number, and named types whose underlying type is one of those.
// Anything else, including a string and a value out of range, reports false.
func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return intFromInt64(n)
	case float64:
		return intFromFloat(n)
	case int8:
		return int(n), true
	case int16:
		return int(n), true
	case int32:
		return int(n), true
	case uint:
		return intFromUint64(uint64(n))
	case uint8:
		return int(n), true
	case uint16:
		return int(n), true
	case uint32:
		return intFromUint64(uint64(n))
	case uint64:
		return intFromUint64(n)
	case float32:
		return intFromFloat(float64(n))
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return intFromInt64(i)
		}
		if f, err := n.Float64(); err == nil {
			return intFromFloat(f)
		}
		return 0, false
	case nil, string, bool:
		return 0, false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return intFromInt64(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return intFromUint64(rv.Uint())
	case reflect.Float32, reflect.Float64:
		return intFromFloat(rv.Float())
	}
	return 0, false
}

// toFloat64 reports v as a float64, and 0 with false when it is not one. It
// accepts every integer and float type, json.Number, and named types whose
// underlying type is one of those. Anything else, including a string, reports
// false.
func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		// A number out of the float64 range parses to +Inf with an error, and
		// "NaN" and "Inf" parse without one: none of them is a number to use.
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case nil, string, bool:
		return 0, false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(rv.Uint()), true
	case reflect.Float32, reflect.Float64:
		return rv.Float(), true
	}
	return 0, false
}

// toString reports v as a string. It accepts string and named types whose
// underlying type is string. A json.Number is a number, not a string.
func toString(v any) (string, bool) {
	switch s := v.(type) {
	case string:
		return s, true
	case nil, json.Number, int, int64, float64, bool:
		return "", false
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
		return rv.String(), true
	}
	return "", false
}

// toBool reports v as a bool. It accepts bool and named types whose
// underlying type is bool.
func toBool(v any) (bool, bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	case nil, string, int, int64, float64:
		return false, false
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Bool {
		return rv.Bool(), true
	}
	return false, false
}
