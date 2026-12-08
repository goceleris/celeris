package postgres

import (
	"database/sql"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// A binary-only type with no codec never reaches a *string as raw wire bytes: it
// is an error naming the type. *[]byte and *any keep the wire bytes (v1.5.11), a
// type that is not listed (an enum's binary form is its text) is left alone,
// and the simple protocol's text is the value.
func TestScanRawBinaryOnlyTypeIntoString(t *testing.T) {
	raw := make([]byte, 16)
	binaryCol := func(oid uint32) protocol.ColumnDesc {
		return protocol.ColumnDesc{TypeOID: oid, FormatCode: protocol.FormatBinary}
	}
	for _, oid := range []uint32{600, 790, 1560, 3904, 3614, 1231, 1182, 1041, 1187, 1183, 1028, 651, 775, 1040, 1270, 2970, 5038} {
		var s string
		err := scanRaw(&s, raw, nil, binaryCol(oid), false)
		if err == nil || !strings.Contains(err.Error(), binaryOnlyTypes[oid]) || !strings.Contains(err.Error(), "::text") || s != "" {
			t.Errorf("oid %d into *string: got %q err %v, want an error naming %q and ::text", oid, s, err, binaryOnlyTypes[oid])
		}
		var b []byte
		if err := scanRaw(&b, raw, nil, binaryCol(oid), false); err != nil || len(b) != 16 {
			t.Errorf("oid %d into *[]byte: got %q err %v, want the wire bytes (as v1.5.11)", oid, b, err)
		}
		var a any
		if err := scanRaw(&a, raw, nil, binaryCol(oid), false); err != nil {
			t.Errorf("oid %d into *any: %v", oid, err)
		} else if got, ok := a.([]byte); !ok || len(got) != 16 {
			t.Errorf("oid %d into *any: got %#v, want the raw bytes as in v1.5.11", oid, a)
		}
	}
	// An unlisted OID (an enum, for one) keeps v1.5.11: the binary form is the text.
	var s string
	if err := scanRaw(&s, []byte("happy"), nil, binaryCol(90001), false); err != nil || s != "happy" {
		t.Errorf("unlisted OID: got %q err %v, want happy", s, err)
	}
	// The simple protocol reads text: the text is the value.
	if err := scanRaw(&s, []byte("(1,2)"), nil, protocol.ColumnDesc{TypeOID: 600}, true); err != nil || s != "(1,2)" {
		t.Errorf("text format: got %q err %v", s, err)
	}
	// A NULL is a NULL.
	s = "STALE"
	if err := scanRaw(&s, nil, nil, binaryCol(600), false); err != nil || s != "" {
		t.Errorf("NULL: got %q err %v", s, err)
	}
}

// A streamed row (64 rows or more on the event loop) gets the same error.
func TestStreamedRowBinaryOnlyTypeIntoString(t *testing.T) {
	rowCh := make(chan [][]byte, 1)
	rowCh <- [][]byte{make([]byte, 16)}
	close(rowCh)
	doneCh := make(chan struct{})
	close(doneCh)
	var errVal atomic.Pointer[error]
	sr := &streamRows{
		columns: []protocol.ColumnDesc{{Name: "i", TypeOID: 600, FormatCode: protocol.FormatBinary}},
		codecs:  []*protocol.TypeCodec{nil},
		rowCh:   rowCh,
		doneCh:  doneCh,
		errVal:  &errVal,
	}
	rows := acquireRows(sr, nil, nil)
	if !rows.Next() {
		t.Fatal("no row")
	}
	var s string
	if err := rows.Scan(&s); err == nil || !strings.Contains(err.Error(), "point") || !strings.Contains(err.Error(), "::text") {
		t.Errorf("got %q err %v, want an error naming point and ::text", s, err)
	}
	var a any
	if err := rows.Scan(&a); err != nil {
		t.Errorf("*any: %v", err)
	}
	var ns sql.NullString
	if err := rows.Scan(&ns); err == nil || !strings.Contains(err.Error(), "point") || !strings.Contains(err.Error(), "::text") {
		t.Errorf("*sql.NullString: got %+v err %v, want an error naming point and ::text", ns, err)
	}
	var bs bytesScanner
	if err := rows.Scan(&bs); err != nil {
		t.Errorf("custom Scanner: %v", err)
	}
}

// bytesScanner is a custom sql.Scanner that records what it was handed.
type bytesScanner struct{ got any }

func (b *bytesScanner) Scan(v any) error { b.got = v; return nil }

// **string, sql.NullString and sql.Null[string] are strings when not NULL: the same error
// as for a *string. A custom Scanner, which may parse the wire form itself,
// still receives the bytes, a NULL is still Valid=false, and the text format is
// the value.
func TestScanRawBinaryOnlyTypeIntoNullString(t *testing.T) {
	wire := make([]byte, 16)
	binaryCol := func(oid uint32) protocol.ColumnDesc {
		return protocol.ColumnDesc{TypeOID: oid, FormatCode: protocol.FormatBinary}
	}
	for _, oid := range []uint32{600, 790, 1560, 3904, 1231, 2970, 5038} {
		var ns sql.NullString
		err := scanRaw(&ns, wire, nil, binaryCol(oid), false)
		if err == nil || !strings.Contains(err.Error(), binaryOnlyTypes[oid]) || !strings.Contains(err.Error(), "::text") || ns.Valid || ns.String != "" {
			t.Errorf("oid %d into *sql.NullString: got %+v err %v, want an error naming %q and ::text", oid, ns, err, binaryOnlyTypes[oid])
		}
		var nt sql.Null[string]
		err = scanRaw(&nt, wire, nil, binaryCol(oid), false)
		if err == nil || !strings.Contains(err.Error(), binaryOnlyTypes[oid]) || !strings.Contains(err.Error(), "::text") || nt.Valid || nt.V != "" {
			t.Errorf("oid %d into *sql.Null[string]: got %+v err %v, want an error naming %q and ::text", oid, nt, err, binaryOnlyTypes[oid])
		}
		var pp *string
		err = scanRaw(&pp, wire, nil, binaryCol(oid), false)
		if err == nil || !strings.Contains(err.Error(), binaryOnlyTypes[oid]) || !strings.Contains(err.Error(), "::text") || pp != nil {
			t.Errorf("oid %d into **string: got %v err %v, want an error naming %q and ::text", oid, pp, err, binaryOnlyTypes[oid])
		}
		var bs bytesScanner
		if err := scanRaw(&bs, wire, nil, binaryCol(oid), false); err != nil {
			t.Errorf("oid %d into a custom Scanner: %v", oid, err)
		} else if got, ok := bs.got.([]byte); !ok || len(got) != 16 {
			t.Errorf("oid %d into a custom Scanner: got %#v, want the raw bytes", oid, bs.got)
		}
		var nb sql.Null[[]byte]
		if err := scanRaw(&nb, wire, nil, binaryCol(oid), false); err != nil || !nb.Valid || len(nb.V) != 16 {
			t.Errorf("oid %d into *sql.Null[[]byte]: got %+v err %v, want the wire bytes", oid, nb, err)
		}
		var na sql.Null[any]
		if err := scanRaw(&na, wire, nil, binaryCol(oid), false); err != nil || !na.Valid {
			t.Errorf("oid %d into *sql.Null[any]: got %+v err %v, want the wire bytes", oid, na, err)
		}
		// NULL.
		ns = sql.NullString{String: "STALE", Valid: true}
		if err := scanRaw(&ns, nil, nil, binaryCol(oid), false); err != nil || ns.Valid {
			t.Errorf("oid %d NULL into *sql.NullString: got %+v err %v, want Valid=false", oid, ns, err)
		}
	}
	// The simple protocol's text is the value; an unlisted OID (an enum) is left alone.
	var ns sql.NullString
	if err := scanRaw(&ns, []byte("(1,2)"), nil, protocol.ColumnDesc{TypeOID: 600}, true); err != nil || !ns.Valid || ns.String != "(1,2)" {
		t.Errorf("text format: got %+v err %v", ns, err)
	}
	ns = sql.NullString{}
	if err := scanRaw(&ns, []byte("happy"), nil, binaryCol(90001), false); err != nil || !ns.Valid || ns.String != "happy" {
		t.Errorf("unlisted OID: got %+v err %v, want happy", ns, err)
	}
}

// The eight types with a binary-to-text codec (time, timetz, interval, inet,
// cidr, macaddr, macaddr8, oid) are asked for in binary on every path and are
// not in the binary-only list: a *string gets the text the codec decodes, an
// *any the same text as a string (oid: an int64), and a *[]byte the wire bytes
// as in v1.5.11. Their arrays have no codec and stay listed.
func TestScanRawDecodedTypes(t *testing.T) {
	for _, c := range []struct {
		oid  uint32
		name string
		wire []byte
		text string
		any  any
	}{
		{protocol.OIDOid, "oid", []byte{0xff, 0xff, 0xff, 0xff}, "4294967295", int64(4294967295)},
		{protocol.OIDTime, "time", []byte{0, 0, 0, 0x0a, 0x8b, 0xe6, 0x26, 0x08}, "12:34:56.789", "12:34:56.789"},
		{protocol.OIDInet, "inet", []byte{2, 24, 0, 4, 192, 168, 1, 5}, "192.168.1.5/24", "192.168.1.5/24"},
		{protocol.OIDInet, "inet /32", []byte{2, 32, 0, 4, 10, 0, 0, 1}, "10.0.0.1", "10.0.0.1"},
		{protocol.OIDCidr, "cidr", []byte{2, 8, 1, 4, 10, 0, 0, 0}, "10.0.0.0/8", "10.0.0.0/8"},
		{protocol.OIDMacaddr, "macaddr", []byte{8, 0, 0x2b, 1, 2, 3}, "08:00:2b:01:02:03", "08:00:2b:01:02:03"},
		{protocol.OIDMacaddr8, "macaddr8", []byte{8, 0, 0x2b, 1, 2, 3, 4, 5}, "08:00:2b:01:02:03:04:05", "08:00:2b:01:02:03:04:05"},
		// timetz and interval wire forms are 12 and 16 bytes.
		{protocol.OIDTimetz, "timetz", []byte{0, 0, 0, 0x0a, 0x8b, 0xe6, 0x26, 0x08, 0xff, 0xff, 0xb2, 0xa8}, "12:34:56.789+05:30", "12:34:56.789+05:30"},
		{protocol.OIDInterval, "interval", []byte{0x00, 0x00, 0x00, 0x01, 0xb8, 0x1e, 0xe6, 0x00, 0, 0, 0, 1, 0, 0, 0, 0}, "1 day 02:03:04", "1 day 02:03:04"},
	} {
		codec := protocol.LookupOID(c.oid)
		if codec == nil || codec.DecodeBinary == nil {
			t.Fatalf("%s: no binary decoder registered", c.name)
		}
		if _, listed := binaryOnlyTypes[c.oid]; listed || needsTextResult(c.oid) {
			t.Errorf("%s (oid %d) is listed as read in text, but it has a decoder", c.name, c.oid)
		}
		if f := resultFormatsFor([]protocol.ColumnDesc{{TypeOID: c.oid}}); len(f) != 1 || f[0] != protocol.FormatBinary {
			t.Errorf("%s: result formats %v, want binary", c.name, f)
		}
		col := protocol.ColumnDesc{TypeOID: c.oid, FormatCode: protocol.FormatBinary}
		var s string
		if err := scanRaw(&s, c.wire, codec, col, false); err != nil || s != c.text {
			t.Errorf("%s into *string: %q err %v, want %q", c.name, s, err, c.text)
		}
		var b []byte
		if err := scanRaw(&b, c.wire, codec, col, false); err != nil || !slices.Equal(b, c.wire) {
			t.Errorf("%s into *[]byte: %x err %v, want the wire bytes %x (as v1.5.11)", c.name, b, err, c.wire)
		}
		var a any
		if err := scanRaw(&a, c.wire, codec, col, false); err != nil || a != c.any {
			t.Errorf("%s into *any: %#v err %v, want %#v", c.name, a, err, c.any)
		}
		// The other destinations follow the decoded value, as for int4: a
		// custom sql.Scanner and a sql.Null[any] get the decoded value (a
		// string, an int64 for oid), not the wire bytes v1.5.11 handed them;
		// a sql.Null[[]byte] gets the text bytes; the nullable strings and a
		// **string get the text.
		var sc bytesScanner
		if err := scanRaw(&sc, c.wire, codec, col, false); err != nil || sc.got != c.any {
			t.Errorf("%s into a custom Scanner: %#v err %v, want the decoded value %#v", c.name, sc.got, err, c.any)
		}
		var na sql.Null[any]
		if err := scanRaw(&na, c.wire, codec, col, false); err != nil || !na.Valid || na.V != c.any {
			t.Errorf("%s into *sql.Null[any]: %+v err %v, want %#v", c.name, na, err, c.any)
		}
		var nb sql.Null[[]byte]
		if err := scanRaw(&nb, c.wire, codec, col, false); err != nil || !nb.Valid || string(nb.V) != c.text {
			t.Errorf("%s into *sql.Null[[]byte]: %+v err %v, want the text %q", c.name, nb, err, c.text)
		}
		var ns sql.NullString
		if err := scanRaw(&ns, c.wire, codec, col, false); err != nil || !ns.Valid || ns.String != c.text {
			t.Errorf("%s into *sql.NullString: %+v err %v, want %q", c.name, ns, err, c.text)
		}
		var nt sql.Null[string]
		if err := scanRaw(&nt, c.wire, codec, col, false); err != nil || !nt.Valid || nt.V != c.text {
			t.Errorf("%s into *sql.Null[string]: %+v err %v, want %q", c.name, nt, err, c.text)
		}
		var pp *string
		if err := scanRaw(&pp, c.wire, codec, col, false); err != nil || pp == nil || *pp != c.text {
			t.Errorf("%s into **string: %v err %v, want %q", c.name, pp, err, c.text)
		}
		// NULL is still NULL.
		sc = bytesScanner{got: "STALE"}
		if err := scanRaw(&sc, nil, codec, col, false); err != nil || sc.got != nil {
			t.Errorf("%s NULL into a custom Scanner: %#v err %v, want nil", c.name, sc.got, err)
		}
	}
}

// An oid is a number: it scans into the float and bool destinations as an
// integer column does (v1.5.11 held its wire bytes, which neither accepted).
func TestScanRawOidIntoNumberDestinations(t *testing.T) {
	codec := protocol.LookupOID(protocol.OIDOid)
	col := protocol.ColumnDesc{TypeOID: protocol.OIDOid, FormatCode: protocol.FormatBinary}
	wire := []byte{0, 0, 0, 1}
	var f float64
	if err := scanRaw(&f, wire, codec, col, false); err != nil || f != 1 {
		t.Errorf("oid into *float64: %v err %v", f, err)
	}
	var b bool
	if err := scanRaw(&b, wire, codec, col, false); err != nil || !b {
		t.Errorf("oid into *bool: %v err %v", b, err)
	}
	var n int64
	if err := scanRaw(&n, []byte{0xff, 0xff, 0xff, 0xff}, codec, col, false); err != nil || n != 4294967295 {
		t.Errorf("oid into *int64: %d err %v", n, err)
	}
}

// A streamed row (the event loop's asynchronous path past 64 rows) holds the
// decoded value; a native *[]byte of the eight decoded types still gets the
// wire bytes, as on the buffered path (decision 1), and *string the text.
func TestStreamedRowBytesOfTheEightAreWireBytes(t *testing.T) {
	for _, c := range []struct {
		oid  uint32
		wire []byte
		text string
	}{
		{protocol.OIDInet, []byte{2, 32, 0, 4, 10, 0, 0, 1}, "10.0.0.1"},
		{protocol.OIDMacaddr, []byte{8, 0, 0x2b, 1, 2, 3}, "08:00:2b:01:02:03"},
		{protocol.OIDOid, []byte{0xff, 0xff, 0xff, 0xff}, "4294967295"},
		{protocol.OIDTime, []byte{0, 0, 0, 10, 0x8b, 0xe6, 0x26, 0x08}, "12:34:56.789"},
	} {
		rowCh := make(chan [][]byte, 1)
		rowCh <- [][]byte{c.wire}
		close(rowCh)
		doneCh := make(chan struct{})
		close(doneCh)
		var errVal atomic.Pointer[error]
		sr := &streamRows{
			columns: []protocol.ColumnDesc{{Name: "v", TypeOID: c.oid, FormatCode: protocol.FormatBinary}},
			codecs:  []*protocol.TypeCodec{protocol.LookupOID(c.oid)},
			rowCh:   rowCh,
			doneCh:  doneCh,
			errVal:  &errVal,
		}
		rows := acquireRows(sr, nil, nil)
		if !rows.Next() {
			t.Fatalf("oid %d: no row", c.oid)
		}
		var b []byte
		if err := rows.Scan(&b); err != nil || !slices.Equal(b, c.wire) {
			t.Errorf("oid %d streamed into *[]byte: %q err %v, want the wire bytes %q", c.oid, b, err, c.wire)
		}
		var s string
		if err := rows.Scan(&s); err != nil || s != c.text {
			t.Errorf("oid %d streamed into *string: %q err %v, want %q", c.oid, s, err, c.text)
		}
		// A custom sql.Scanner gets the decoded value streamed as buffered (a
		// string, an int64 for oid), not the wire bytes.
		var want any = c.text
		if c.oid == protocol.OIDOid {
			want = int64(4294967295)
		}
		var sc bytesScanner
		if err := rows.Scan(&sc); err != nil || sc.got != want {
			t.Errorf("oid %d streamed into a custom Scanner: %#v err %v, want %#v", c.oid, sc.got, err, want)
		}
		_ = rows.Close()
	}
}

// decodedFixtures are the eight decoded types: their wire bytes, the server's
// text for the same value (the default settings) and the value both decoders
// give (a string, an int64 for oid).
var decodedFixtures = []struct {
	oid  uint32
	name string
	wire []byte
	text string
	any  any
}{
	{protocol.OIDOid, "oid", []byte{0xff, 0xff, 0xff, 0xff}, "4294967295", int64(4294967295)},
	{protocol.OIDTime, "time", []byte{0, 0, 0, 0x0a, 0x8b, 0xe6, 0x26, 0x08}, "12:34:56.789", "12:34:56.789"},
	{protocol.OIDInet, "inet", []byte{2, 24, 0, 4, 192, 168, 1, 5}, "192.168.1.5/24", "192.168.1.5/24"},
	{protocol.OIDInet, "inet /32", []byte{2, 32, 0, 4, 10, 0, 0, 1}, "10.0.0.1", "10.0.0.1"},
	{protocol.OIDCidr, "cidr", []byte{2, 8, 1, 4, 10, 0, 0, 0}, "10.0.0.0/8", "10.0.0.0/8"},
	{protocol.OIDMacaddr, "macaddr", []byte{8, 0, 0x2b, 1, 2, 3}, "08:00:2b:01:02:03", "08:00:2b:01:02:03"},
	{protocol.OIDMacaddr8, "macaddr8", []byte{8, 0, 0x2b, 1, 2, 3, 4, 5}, "08:00:2b:01:02:03:04:05", "08:00:2b:01:02:03:04:05"},
	// timetz and interval wire forms are 12 and 16 bytes.
	{protocol.OIDTimetz, "timetz", []byte{0, 0, 0, 0x0a, 0x8b, 0xe6, 0x26, 0x08, 0xff, 0xff, 0xb2, 0xa8}, "12:34:56.789+05:30", "12:34:56.789+05:30"},
	{protocol.OIDInterval, "interval", []byte{0x00, 0x00, 0x00, 0x01, 0xb8, 0x1e, 0xe6, 0x00, 0, 0, 0, 1, 0, 0, 0, 0}, "1 day 02:03:04", "1 day 02:03:04"},
}

// The text result format (simple protocol, no arguments) and the binary one (a
// query with arguments) give the same decoded value, Go type included: an *any,
// a custom sql.Scanner and database/sql get it on both paths, as for int4. A
// *[]byte keeps the raw cell: the wire bytes in binary, the text in text.
func TestDecodedTypesSameValueOnBothPaths(t *testing.T) {
	for _, c := range decodedFixtures {
		codec := protocol.LookupOID(c.oid)
		binCol := protocol.ColumnDesc{TypeOID: c.oid, FormatCode: protocol.FormatBinary}
		txtCol := protocol.ColumnDesc{TypeOID: c.oid, FormatCode: protocol.FormatText}
		bv, err := decodeToValue(c.wire, codec, binCol, false)
		if err != nil {
			t.Fatalf("%s binary: %v", c.name, err)
		}
		tv, err := decodeToValue([]byte(c.text), codec, txtCol, true)
		if err != nil {
			t.Fatalf("%s text: %v", c.name, err)
		}
		if bv != c.any || tv != c.any {
			t.Errorf("%s: binary path %#v, text path %#v, want %#v on both", c.name, bv, tv, c.any)
		}
		for _, path := range []struct {
			raw  []byte
			col  protocol.ColumnDesc
			text bool
			name string
		}{{c.wire, binCol, false, "binary"}, {[]byte(c.text), txtCol, true, "text"}} {
			var a any
			if err := scanRaw(&a, path.raw, codec, path.col, path.text); err != nil || a != c.any {
				t.Errorf("%s %s into *any: %#v err %v, want %#v", c.name, path.name, a, err, c.any)
			}
			var sc bytesScanner
			if err := scanRaw(&sc, path.raw, codec, path.col, path.text); err != nil || sc.got != c.any {
				t.Errorf("%s %s into a custom Scanner: %#v err %v, want %#v", c.name, path.name, sc.got, err, c.any)
			}
			var str string
			if err := scanRaw(&str, path.raw, codec, path.col, path.text); err != nil || str != c.text {
				t.Errorf("%s %s into *string: %q err %v, want %q", c.name, path.name, str, err, c.text)
			}
			var b []byte
			if err := scanRaw(&b, path.raw, codec, path.col, path.text); err != nil || !slices.Equal(b, path.raw) {
				t.Errorf("%s %s into *[]byte: %q err %v, want the raw cell %q", c.name, path.name, b, err, path.raw)
			}
		}
	}
}

// A streamed row in text format (the simple protocol, 64 rows or more on the
// event loop): a *[]byte of the eight holds the server's text, as buffered,
// while a *string, an *any and a custom Scanner get the decoded value. An oid
// is an int64 on this path, which convertAssign cannot store into a *[]byte, so
// the raw cell is what the *[]byte must get.
func TestStreamedTextRowBytesOfTheEightAreTheText(t *testing.T) {
	for _, c := range []struct {
		oid  uint32
		text string
		any  any
	}{
		{protocol.OIDOid, "4294967295", int64(4294967295)},
		{protocol.OIDTime, "12:34:56.789", "12:34:56.789"},
		{protocol.OIDInet, "192.168.1.5/24", "192.168.1.5/24"},
		{protocol.OIDInterval, "1 year 2 mons -3 days +04:05:06.789", "1 year 2 mons -3 days +04:05:06.789"},
	} {
		rowCh := make(chan [][]byte, 1)
		rowCh <- [][]byte{[]byte(c.text)}
		close(rowCh)
		doneCh := make(chan struct{})
		close(doneCh)
		var errVal atomic.Pointer[error]
		sr := &streamRows{
			columns:    []protocol.ColumnDesc{{Name: "v", TypeOID: c.oid, FormatCode: protocol.FormatText}},
			codecs:     []*protocol.TypeCodec{protocol.LookupOID(c.oid)},
			rowCh:      rowCh,
			doneCh:     doneCh,
			errVal:     &errVal,
			textFormat: true,
		}
		rows := acquireRows(sr, nil, nil)
		if !rows.Next() {
			t.Fatalf("oid %d: no row", c.oid)
		}
		var b []byte
		if err := rows.Scan(&b); err != nil || string(b) != c.text {
			t.Errorf("oid %d streamed text into *[]byte: %q err %v, want the text %q", c.oid, b, err, c.text)
		}
		var s string
		if err := rows.Scan(&s); err != nil || s != c.text {
			t.Errorf("oid %d streamed text into *string: %q err %v, want %q", c.oid, s, err, c.text)
		}
		var a any
		if err := rows.Scan(&a); err != nil || a != c.any {
			t.Errorf("oid %d streamed text into *any: %#v err %v, want %#v", c.oid, a, err, c.any)
		}
		var sc bytesScanner
		if err := rows.Scan(&sc); err != nil || sc.got != c.any {
			t.Errorf("oid %d streamed text into a custom Scanner: %#v err %v, want %#v", c.oid, sc.got, err, c.any)
		}
		_ = rows.Close()
	}
}

// An oid on the text path (simple protocol) into the numeric destinations, as
// measured: *int64, *float64 and *bool take the number (the text decoder gives
// an int64), *int32 takes it up to 2^31-1 and is a range error above, and
// *uint32 takes it over the full unsigned range, as it does with arguments.
func TestOidTextIntoNumericDestinations(t *testing.T) {
	codec := protocol.LookupOID(protocol.OIDOid)
	col := protocol.ColumnDesc{TypeOID: protocol.OIDOid, FormatCode: protocol.FormatText}
	scan := func(dest any, txt string) error { return scanRaw(dest, []byte(txt), codec, col, true) }
	for _, c := range []struct {
		txt string
		n   int64
	}{{"26", 26}, {"4294967295", 4294967295}} {
		var i64 int64
		if err := scan(&i64, c.txt); err != nil || i64 != c.n {
			t.Errorf("%s into *int64: %d err %v", c.txt, i64, err)
		}
		var f float64
		if err := scan(&f, c.txt); err != nil || f != float64(c.n) {
			t.Errorf("%s into *float64: %v err %v", c.txt, f, err)
		}
		var b bool
		if err := scan(&b, c.txt); err != nil || !b {
			t.Errorf("%s into *bool: %v err %v", c.txt, b, err)
		}
		var u uint32
		if err := scan(&u, c.txt); err != nil || int64(u) != c.n {
			t.Errorf("%s into *uint32: %d err %v, want %d (as with arguments)", c.txt, u, err, c.n)
		}
	}
	var i32 int32
	if err := scan(&i32, "26"); err != nil || i32 != 26 {
		t.Errorf("26 into *int32: %d err %v", i32, err)
	}
	if err := scan(&i32, "4294967295"); err == nil || !strings.Contains(err.Error(), "out of range for int32") {
		t.Errorf("4294967295 into *int32: %d err %v, want a range error", i32, err)
	}
}
