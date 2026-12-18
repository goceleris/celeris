package protocol

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
)

// Binary-to-text codecs: the binary result form of these types is decoded into
// the text the server itself prints for the value (the output of ::text under
// the default settings). They exist so a string destination, and database/sql,
// get a value instead of an error or raw wire bytes. Each also has a text
// decoder for the text result format (simple protocol) that gives the same Go
// type as its binary decoder, as every other built-in type does: a string of
// the server's text (decodeTextAsString), an int64 for oid. So a database/sql
// any, a custom sql.Scanner and a native *any get the same value with and
// without arguments. No encoder is registered (a parameter is never encoded
// through these).
//
// The binary form carries no style, so the binary decoder of an interval always
// prints the IntervalStyle "postgres" form, the default. On the simple protocol
// the server prints the session's IntervalStyle, and the text decoder returns
// that text as it is: under the default style both paths give the same string;
// under another IntervalStyle (sql_standard, iso_8601, postgres_verbose) the
// simple protocol gives the session's form and a query with arguments the
// postgres form.

// OIDOid is the type OID of oid.
const OIDOid uint32 = 26

// -------------------- oid --------------------

// decodeOidBinary decodes an oid (an unsigned 32-bit number) to an int64, whose
// text is the oid's text. database/sql has no unsigned type; int64 holds the
// whole range.
func decodeOidBinary(src []byte) (driver.Value, error) {
	if len(src) != 4 {
		return nil, fmt.Errorf("postgres/protocol: oid length = %d", len(src))
	}
	return int64(binary.BigEndian.Uint32(src)), nil
}

// decodeOidText parses the text of an oid, an unsigned 32-bit number, to the
// int64 decodeOidBinary gives for the same value. The whole unsigned range is
// accepted (0 to 4294967295); anything else (a sign, a value above the range, a
// non-digit, an empty cell) is an error, never a zero.
func decodeOidText(src []byte) (driver.Value, error) {
	if len(src) == 0 || len(src) > 10 {
		return nil, fmt.Errorf("postgres/protocol: invalid oid text %q", src)
	}
	var n uint64
	for _, c := range src {
		if c < '0' || c > '9' {
			return nil, fmt.Errorf("postgres/protocol: invalid oid text %q", src)
		}
		n = n*10 + uint64(c-'0')
	}
	if n > math.MaxUint32 {
		return nil, fmt.Errorf("postgres/protocol: oid %s out of range", src)
	}
	return int64(n), nil
}

// decodeTextAsString is the text decoder of the seven binary-to-text types that
// decode to a string (time, timetz, interval, inet, cidr, macaddr, macaddr8): the
// text result format is the server's text, returned as a string, the Go type
// their binary decoder gives.
func decodeTextAsString(src []byte) (driver.Value, error) {
	return string(src), nil
}

func init() {
	RegisterType(&TypeCodec{OID: OIDOid, Name: "oid", DecodeBinary: decodeOidBinary, DecodeText: decodeOidText, ScanType: reflect.TypeOf(int64(0))})
}
