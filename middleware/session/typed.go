package session

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
)

// The typed getters read a value that was stored by [Session.Set] in this
// request, or loaded from the store, where the default encoding is JSON and
// every number comes back as float64. The helpers below accept every numeric
// type a value can have in either place, so a getter does not depend on
// whether a save and load happened in between.

// The conversions take the width of int in bits as a parameter, so the range
// rules for a 32-bit int are tested on any platform; toInt passes the width
// of the platform's int.

// intFromFloat converts f to an int of the given width when f is a whole
// number in range.
func intFromFloat(f float64, bits int) (int, bool) {
	// f != Trunc(f) is also true for NaN. The bounds are exact powers of two:
	// float64(math.MaxInt64) rounds up to 2^63 and would let 2^63 through.
	lim := float64(uint64(1) << (bits - 1)) // exact: a power of two
	if f != math.Trunc(f) || f < -lim || f >= lim {
		return 0, false
	}
	return intFromInt64(int64(f), bits)
}

// intFromInt64 converts n to an int of the given width, failing when n does
// not fit. The value is 0 whenever the result is false.
func intFromInt64(n int64, bits int) (int, bool) {
	if bits < 64 {
		lim := int64(1) << (bits - 1)
		if n < -lim || n >= lim {
			return 0, false
		}
	}
	return int(n), true
}

// intFromUint64 converts n to an int of the given width when n does not
// exceed its maximum.
func intFromUint64(n uint64, bits int) (int, bool) {
	if n > uint64(1)<<(bits-1)-1 {
		return 0, false
	}
	return int(n), true
}

// toInt reports v as an int, and 0 with false when it is not one. It accepts
// every integer type, float32 and float64 holding a whole number in range,
// json.Number, and named types whose underlying type is one of those.
// Anything else, including a string and a value out of range, reports false.
func toInt(v any) (int, bool) { return toIntBits(v, strconv.IntSize) }

// toIntBits is toInt for an int that is bits wide.
func toIntBits(v any, bits int) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return intFromInt64(n, bits)
	case float64:
		return intFromFloat(n, bits)
	case int8:
		return int(n), true
	case int16:
		return int(n), true
	case int32:
		return int(n), true
	case uint:
		return intFromUint64(uint64(n), bits)
	case uint8:
		return int(n), true
	case uint16:
		return int(n), true
	case uint32:
		return intFromUint64(uint64(n), bits)
	case uint64:
		return intFromUint64(n, bits)
	case float32:
		return intFromFloat(float64(n), bits)
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return intFromInt64(i, bits)
		}
		if errors.Is(err, strconv.ErrRange) {
			// An integer literal outside int64: Float64 would round it to
			// +-2^63 and the lower bound would then be accepted.
			return 0, false
		}
		if f, err := n.Float64(); err == nil {
			return intFromFloat(f, bits)
		}
		return 0, false
	case nil, string, bool:
		return 0, false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return intFromInt64(rv.Int(), bits)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return intFromUint64(rv.Uint(), bits)
	case reflect.Float32, reflect.Float64:
		return intFromFloat(rv.Float(), bits)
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
