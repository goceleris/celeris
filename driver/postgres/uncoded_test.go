package postgres

import (
	"database/sql"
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
	interval := make([]byte, 16)
	binaryCol := func(oid uint32) protocol.ColumnDesc {
		return protocol.ColumnDesc{TypeOID: oid, FormatCode: protocol.FormatBinary}
	}
	for _, oid := range []uint32{1186, 1083, 869, 650, 829, 26, 1231, 1182, 2970, 5038} {
		var s string
		err := scanRaw(&s, interval, nil, binaryCol(oid), false)
		if err == nil || !strings.Contains(err.Error(), binaryOnlyTypes[oid]) || !strings.Contains(err.Error(), "::text") || s != "" {
			t.Errorf("oid %d into *string: got %q err %v, want an error naming %q and ::text", oid, s, err, binaryOnlyTypes[oid])
		}
		var b []byte
		if err := scanRaw(&b, interval, nil, binaryCol(oid), false); err != nil || len(b) != 16 {
			t.Errorf("oid %d into *[]byte: got %q err %v, want the wire bytes (as v1.5.11)", oid, b, err)
		}
		var a any
		if err := scanRaw(&a, interval, nil, binaryCol(oid), false); err != nil {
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
	if err := scanRaw(&s, []byte("1 day 02:03:04"), nil, protocol.ColumnDesc{TypeOID: 1186}, true); err != nil || s != "1 day 02:03:04" {
		t.Errorf("text format: got %q err %v", s, err)
	}
	// A NULL is a NULL.
	s = "STALE"
	if err := scanRaw(&s, nil, nil, binaryCol(1186), false); err != nil || s != "" {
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
		columns: []protocol.ColumnDesc{{Name: "i", TypeOID: 1186, FormatCode: protocol.FormatBinary}},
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
	if err := rows.Scan(&s); err == nil || !strings.Contains(err.Error(), "interval") || !strings.Contains(err.Error(), "::text") {
		t.Errorf("got %q err %v, want an error naming interval and ::text", s, err)
	}
	var a any
	if err := rows.Scan(&a); err != nil {
		t.Errorf("*any: %v", err)
	}
	var ns sql.NullString
	if err := rows.Scan(&ns); err == nil || !strings.Contains(err.Error(), "interval") || !strings.Contains(err.Error(), "::text") {
		t.Errorf("*sql.NullString: got %+v err %v, want an error naming interval and ::text", ns, err)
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
	for _, oid := range []uint32{1186, 1083, 869, 26, 1231, 2970, 5038} {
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
	if err := scanRaw(&ns, []byte("1 day"), nil, protocol.ColumnDesc{TypeOID: 1186}, true); err != nil || !ns.Valid || ns.String != "1 day" {
		t.Errorf("text format: got %+v err %v", ns, err)
	}
	ns = sql.NullString{}
	if err := scanRaw(&ns, []byte("happy"), nil, binaryCol(90001), false); err != nil || !ns.Valid || ns.String != "happy" {
		t.Errorf("unlisted OID: got %+v err %v, want happy", ns, err)
	}
}
