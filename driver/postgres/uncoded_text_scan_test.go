package postgres

import (
	"database/sql"
	"testing"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// A column of a type with no codec that the server sent in text (what a cached
// or prepared statement asks for) is the value, in every string destination:
// the guard of the binary form does not fire, and a custom Scanner gets the
// same bytes. This is the text counterpart of
// TestScanRawBinaryOnlyTypeIntoNullString.
func TestScanRawTextFormatUncodedTypeIsTheValue(t *testing.T) {
	const text = "10:20:10,14"
	textCol := func(oid uint32) protocol.ColumnDesc {
		return protocol.ColumnDesc{TypeOID: oid, FormatCode: protocol.FormatText}
	}
	for _, oid := range []uint32{2970, 5038, 1186, 869, 1231} {
		wire := []byte(text)
		var s string
		if err := scanRaw(&s, wire, nil, textCol(oid), false); err != nil || s != text {
			t.Errorf("oid %d into *string: got %q err %v, want %q", oid, s, err, text)
		}
		var ns sql.NullString
		if err := scanRaw(&ns, wire, nil, textCol(oid), false); err != nil || !ns.Valid || ns.String != text {
			t.Errorf("oid %d into *sql.NullString: got %+v err %v, want %q", oid, ns, err, text)
		}
		var nt sql.Null[string]
		if err := scanRaw(&nt, wire, nil, textCol(oid), false); err != nil || !nt.Valid || nt.V != text {
			t.Errorf("oid %d into *sql.Null[string]: got %+v err %v, want %q", oid, nt, err, text)
		}
		var pp *string
		if err := scanRaw(&pp, wire, nil, textCol(oid), false); err != nil || pp == nil || *pp != text {
			t.Errorf("oid %d into **string: got %v err %v, want %q", oid, pp, err, text)
		}
		var b []byte
		if err := scanRaw(&b, wire, nil, textCol(oid), false); err != nil || string(b) != text {
			t.Errorf("oid %d into *[]byte: got %q err %v, want %q", oid, b, err, text)
		}
		var bs bytesScanner
		if err := scanRaw(&bs, wire, nil, textCol(oid), false); err != nil {
			t.Errorf("oid %d into a custom Scanner: %v", oid, err)
		} else if got, ok := bs.got.([]byte); !ok || string(got) != text {
			t.Errorf("oid %d into a custom Scanner: got %#v, want the text", oid, bs.got)
		}
	}
}
