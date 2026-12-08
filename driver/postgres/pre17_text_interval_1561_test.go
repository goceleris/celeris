package postgres

import (
	"database/sql"
	"testing"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// TestPre17IntervalCodecGivesTheSameValueOnBothPaths: a connection to
// PostgreSQL 14, 15 or 16 swaps every interval column to
// protocol.IntervalPre17Codec. Its text decoder must give what the registered
// interval codec gives, so a result without arguments (text format) is a string
// on those servers too, not the raw []byte, for *any, a custom Scanner and
// sql.Null[any], buffered and through decodeToValue.
func TestPre17IntervalCodecGivesTheSameValueOnBothPaths(t *testing.T) {
	reg := protocol.LookupOID(protocol.OIDInterval)
	pre := protocol.IntervalPre17Codec
	if reg == nil || reg.DecodeText == nil {
		t.Fatal("the registered interval codec has no text decoder")
	}
	if pre.DecodeText == nil {
		t.Fatal("IntervalPre17Codec has no text decoder: a pre-17 connection hands the raw []byte without arguments")
	}
	const text = "1 year 2 mons -3 days +04:05:06.789"
	for _, c := range []struct {
		name  string
		codec *protocol.TypeCodec
	}{{"registered", reg}, {"pre17", pre}} {
		col := protocol.ColumnDesc{TypeOID: protocol.OIDInterval, FormatCode: protocol.FormatText}
		v, err := decodeToValue([]byte(text), c.codec, col, true)
		if err != nil || v != text {
			t.Errorf("%s: decodeToValue on the text path = %#v err %v, want the string %q", c.name, v, err, text)
		}
		var a any
		if err := scanRaw(&a, []byte(text), c.codec, col, true); err != nil || a != text {
			t.Errorf("%s: *any on the text path = %#v err %v, want the string %q", c.name, a, err, text)
		}
		var sc bytesScanner
		if err := scanRaw(&sc, []byte(text), c.codec, col, true); err != nil || sc.got != text {
			t.Errorf("%s: a custom Scanner on the text path got %#v err %v, want the string %q", c.name, sc.got, err, text)
		}
		var na sql.Null[any]
		if err := scanRaw(&na, []byte(text), c.codec, col, true); err != nil || !na.Valid || na.V != text {
			t.Errorf("%s: *sql.Null[any] on the text path = %+v err %v, want the string %q", c.name, na, err, text)
		}
		var b []byte
		if err := scanRaw(&b, []byte(text), c.codec, col, true); err != nil || string(b) != text {
			t.Errorf("%s: *[]byte on the text path = %q err %v, want the text bytes (unchanged)", c.name, b, err)
		}
	}
}

// TestOidTextIntoUint32: an oid without arguments (text format) scans into a
// *uint32 as it does with arguments, over the full unsigned range, and refuses
// what does not fit.
func TestOidTextIntoUint32(t *testing.T) {
	codec := protocol.LookupOID(protocol.OIDOid)
	col := protocol.ColumnDesc{TypeOID: protocol.OIDOid, FormatCode: protocol.FormatText}
	for _, c := range []struct {
		text string
		want uint32
	}{{"0", 0}, {"42", 42}, {"4294967295", 4294967295}} {
		var u uint32
		if err := scanRaw(&u, []byte(c.text), codec, col, true); err != nil || u != c.want {
			t.Errorf("oid %q into *uint32 on the text path = %d err %v, want %d", c.text, u, err, c.want)
		}
	}
	for _, bad := range []string{"-1", "4294967296", "x"} {
		var u uint32
		if err := scanRaw(&u, []byte(bad), codec, col, true); err == nil {
			t.Errorf("oid %q into *uint32 on the text path = %d with no error, want an error", bad, u)
		}
	}
}
