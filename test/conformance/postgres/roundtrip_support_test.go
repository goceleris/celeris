//go:build postgres

package postgres_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/goceleris/celeris/test/internal/supporttable"
)

// TestSupportTable builds the PostgreSQL "supported types" table from the
// declarations the round-trip matrix runs (rtCases, rtArgCases and the
// classifier rtKnownBug) and checks it against testdata/supported.json, which
// the documentation site renders. It needs no server and does not read
// rtKnownBugs, so it gives the same table with and without the pgrtbugs tag.
//
// When a fix removes a classification, this test fails until the file is
// regenerated, so the documented support never lags the matrix:
//
//	CELERIS_UPDATE_SUPPORT_TABLES=1 go test -tags postgres -run '^TestSupportTable$' ./test/conformance/postgres/
func TestSupportTable(t *testing.T) {
	tbl := supporttable.Table{
		Driver: "postgres",
		Regen:  "go test -tags postgres -run '^TestSupportTable$' ./test/conformance/postgres/",
	}
	tbl.Sections = []supporttable.Section{
		{ID: "column-types", Title: "Column types read back", Rows: rtSupportTypeRows(t)},
		{ID: "argument-kinds", Title: "Go values passed as arguments", Rows: rtSupportArgRows()},
	}
	for _, sec := range tbl.Sections {
		rtUniqueIDs(t, sec.Rows)
	}
	supporttable.Finish(t, &tbl, rtGaps)
	supporttable.Verify(t, "testdata/supported.json", tbl)
}

// rtVariants are the api/protocol pairs the matrix reads with (the same list
// rtOpenVariants builds). Arguments need the extended protocol, so the
// argument rows skip "simple".
var rtVariants = [][2]string{
	{"sql", "simple"}, {"sql", "ext"}, {"sql", "nocache"}, {"sql", "prep"},
	{"pool", "simple"}, {"pool", "ext"}, {"pool", "nocache"},
}

// rtCode puts the Go type at the start of s in a markdown code span.
func rtCode(s string) string {
	if strings.HasPrefix(s, "Not ") {
		return s
	}
	first, rest, _ := strings.Cut(s, " ")
	if rest != "" {
		rest = " " + rest
	}
	return "`" + first + "`" + rest
}

// rtGapID is the bug id a classification string starts with ("B3 no codec: ...").
func rtGapID(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// rtDestName is the Go type of a destination, as a user writes it.
func rtDestName(dest any) string {
	return strings.ReplaceAll(fmt.Sprintf("%T", dest), "uint8", "byte")
}

// rtRowLabel names the row a case belongs to: its column type, with the
// lengths and the user-created enum named the way a user reads them.
func rtRowLabel(c *rtCase) string {
	switch {
	case c.kind == "datebc":
		return "date (BC, a year before 1)"
	case c.kind == "tsfar":
		return "timestamp, timestamptz (before the year 1708 or after 2292)"
	case c.kind == "arr2d":
		return "int4[][] (two-dimensional)"
	case c.typ == "%ENUM%":
		return "enum (a type you create)"
	case c.typ == "%ENUM%[]":
		return "enum[]"
	case strings.HasPrefix(c.typ, "varchar("):
		return "varchar(n)"
	case strings.HasPrefix(c.typ, "char("):
		return "char(n)"
	}
	return c.typ
}

// rtReturns is what a read into `any` gives, per row label. These are the
// driver's contract for each type (see the codecs in
// internal/driver/postgres/protocol); the matrix asserts them through rtWant.
var rtReturns = map[string]string{
	"bool": "bool", "int2": "int64", "int4": "int64", "int8": "int64",
	"float4": "float64", "float8": "float64", "numeric": "string",
	"text": "string", "varchar(n)": "string", "char(n)": "[]byte", "name": "[]byte",
	"bytea": "[]byte", "json": "[]byte", "uuid": "string",
	"date": "time.Time", "date (BC, a year before 1)": "time.Time", "timestamp": "time.Time", "timestamptz": "time.Time",
	"enum (a type you create)": "[]byte",
	// A binary-to-text decoder: the server's text as a string on a query with
	// arguments, and the text as []byte on a query without (oid: an int64, then
	// the text as []byte).
	"time": "string (the text as []byte on a query without arguments)", "timetz": "string (the text as []byte on a query without arguments)", "interval": "string (the text as []byte on a query without arguments)",
	"inet": "string (the text as []byte on a query without arguments)", "cidr": "string (the text as []byte on a query without arguments)", "macaddr": "string (the text as []byte on a query without arguments)", "macaddr8": "string (the text as []byte on a query without arguments)",
	"oid": "int64 (the text as []byte on a query without arguments)",
	// No codec: the PostgreSQL text form as []byte.
	"numeric[]": "[]byte (text form)", "date[]": "[]byte (text form)", "timestamptz[]": "[]byte (text form)", "enum[]": "[]byte (text form)",
	// Arrays with a codec: a Go slice on binary results, the literal on text results.
	"int2[]": "[]driver.Value", "int4[]": "[]driver.Value", "int8[]": "[]driver.Value", "text[]": "[]driver.Value",
	"varchar[]": "[]driver.Value", "float8[]": "[]driver.Value", "bool[]": "[]driver.Value", "uuid[]": "[]driver.Value",
	"bytea[]": "[]driver.Value", "int4[][] (two-dimensional)": "Not supported (see the known gap)",
	"timestamp, timestamptz (before the year 1708 or after 2292)": "time.Time",
}

func rtSupportTypeRows(t *testing.T) []supporttable.Row {
	var order []string
	byLabel := map[string]*supporttable.Collector{}
	for _, c := range rtCases() {
		c := c
		label := rtRowLabel(&c)
		col := byLabel[label]
		if col == nil {
			ret, ok := rtReturns[label]
			if !ok {
				t.Fatalf("row %q has no entry in rtReturns", label)
			}
			col = supporttable.NewCollector(rtSlug(label), label, rtCode(ret))
			byLabel[label] = col
			order = append(order, label)
		}
		for _, v := range rtVariants {
			scope := v[0] + "/" + v[1]
			cell := func(name, dest string) {
				col.Cell(dest, scope, rtCellGap(&c, v[0], v[1], name))
			}
			cell("any", "any")
			for i, mk := range c.nat {
				d, _ := mk()
				cell(fmt.Sprintf("native%d", i), rtDestName(d))
			}
			if c.text != "" || c.kind == "text" {
				cell("str", "*string")
			}
			if c.text != "" || c.raw != nil {
				cell("bytes", "*[]byte")
			}
		}
		if c.null != nil {
			d, _ := c.null()
			// A NULL is a length of -1 in either format: no classification applies.
			if name := rtDestName(d); !slices.Contains(col.Row().Null, name) {
				col.NullDest(name)
			}
		}
	}
	rows := make([]supporttable.Row, 0, len(order))
	for _, l := range order {
		rows = append(rows, byLabel[l].Row())
	}
	return rows
}

func rtSupportArgRows() []supporttable.Row {
	var order []string
	byLabel := map[string]*supporttable.Collector{}
	for _, c := range rtArgCases() {
		label := rtArgLabel(c.arg)
		if c.null && c.arg != nil {
			label += " holding NULL"
		}
		col := byLabel[label]
		if col == nil {
			col = supporttable.NewCollector(rtSlug(label), label, "")
			byLabel[label] = col
			order = append(order, label)
		}
		for _, v := range rtVariants {
			if v[1] == "simple" {
				continue
			}
			dest := c.typ
			if c.qualifier != "" {
				dest += " (" + c.qualifier + ")"
			}
			col.Cell(dest, v[0]+"/"+v[1], rtArgGap(c.bug, v[0]))
		}
	}
	rows := make([]supporttable.Row, 0, len(order))
	for _, l := range order {
		rows = append(rows, byLabel[l].Row())
	}
	return rows
}

// rtArgLabel names a Go argument kind the way a user writes it.
func rtArgLabel(arg any) string {
	switch arg.(type) {
	case nil:
		return "nil (SQL NULL)"
	case rtNamedString:
		return "your own defined string type"
	case rtNamedInt:
		return "your own defined integer type"
	case rtValuer:
		return "a type that implements driver.Valuer"
	case json.RawMessage:
		return "json.RawMessage"
	}
	return rtDestName(arg)
}

// rtArgBug is the classification of an argument cell on an API. database/sql
// converts the wrappers and integer widths itself since #1340 (CheckNamedValue),
// so the cases classified B6P fail on the native Pool only, which does not use
// that conversion.
func rtArgBug(bug, api string) string {
	if rtGapID(bug) == "B6P" && api == "sql" {
		return ""
	}
	return bug
}

// rtArgGap is the gap of an argument cell.
func rtArgGap(bug, api string) string {
	return rtGapID(rtArgBug(bug, api))
}

func rtSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(s, "[]", " array "), "*", "pointer ")) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// rtUniqueIDs fails the test when two rows of a section share an id (the
// documentation anchors rows by id).
func rtUniqueIDs(t *testing.T, rows []supporttable.Row) {
	t.Helper()
	seen := map[string]string{}
	for _, r := range rows {
		if prev, dup := seen[r.ID]; dup {
			t.Errorf("rows %q and %q have the same id %q", prev, r.Label, r.ID)
		}
		seen[r.ID] = r.Label
	}
}

// rtGaps is the one hand-maintained part of the table: what each classified
// failure means for a user of the driver, how it fails (Kind: an error, whose
// text the user sees in Error, or a wrong value, with no error), and where the
// fix and the issue are. Release is supporttable.V160 for a fix meant for
// v1.6.0, supporttable.V161 for a gap that stays through v1.6.0 and
// supporttable.ByDesign for a decision (the matrix asserts the decided
// behaviour, rtDesign). Match is the text every observed error of the gap
// contains: the run compares how a classified cell fails with Kind and Match,
// so a cell whose failure changes (a wrong value that becomes an error, another
// message) fails the run until the classifier and this entry are updated. A gap
// must be dropped here when its classification leaves rtKnownBug (TestSupportTable
// fails for a stale entry). Every text below was checked against the messages of
// a run (the "fails as classified" lines of go test -v).
var rtGaps = []supporttable.Gap{
	{ID: "B1", Release: supporttable.ByDesign,
		Summary: "Native `Pool`: `*[]byte` keeps the bytes as the server sent them, as v1.5.11; values come from `*string` or a typed destination. On a query with arguments the server sends the binary form of the types the driver decodes (integer, numeric, uuid, array), so a `*[]byte` holds their binary wire bytes, not the text. The same holds for time, timetz, interval, inet, cidr, macaddr, macaddr8 and oid, which the driver decodes to the server's text: on every query with arguments, cached or not, a `*[]byte` holds their binary wire bytes, while a `*string` holds the text and a `*any` the text as a `string` (oid: an `int64`). A built-in type the driver has no decoder for (arrays of numeric, date or timestamptz) comes back as the server's text on a query the driver caches, so a `*[]byte` or a `*any` holds the text; with `auto_cache_statements=false` it comes back in binary, and a `*[]byte` or a `*any` holds the binary wire bytes, as it does for an array of a user-defined enum on every query with arguments."},
	{ID: "B3", Release: supporttable.V161, Kind: supporttable.KindWrong, Fix: "#1367", Issue: "#1411",
		Summary: "With `auto_cache_statements=false`, on a query with arguments, `database/sql` returns the raw binary bytes of a column of a type the driver has no decoder for (arrays of numeric, date or timestamptz), in a `string`, a `[]byte` or an `any`, with no error; with the default settings a query with arguments and a prepared statement return the text. An array of a user-defined enum comes back as the raw binary bytes on every query with arguments, in `database/sql` (a `string`, a `[]byte` or an `any`) and in a `string` of the native `Pool`. The same query without arguments returns the text. time, timetz, interval, inet, cidr, macaddr, macaddr8 and oid have decoders since v1.6.0 and read as the value on every path."},
	{ID: "B3P", Release: supporttable.V161, Kind: supporttable.KindError, Fix: "#1367",
		Summary: "With the native `Pool` and `auto_cache_statements=false`, scanning a column of a type the driver has no decoder for (arrays of numeric, date or timestamptz) into a `string` is an error that names the type, since the raw binary bytes it gave before are not a string; with the default settings the column comes back as the server's text and a `string` holds it. Cast it to text in the query (`SELECT col::text`), or scan it into an `any`. time, timetz, interval, inet, cidr, macaddr, macaddr8 and oid have decoders since v1.6.0 and read as the text.",
		Error:   "celeris-postgres: column 0: celeris-postgres: scan: column of type numeric[] (OID 1231) has no decoder in this driver, so a string would be its raw binary wire form; cast it to text in the query (SELECT col::text) or scan into any",
		Match:   "has no decoder in this driver"},
	{ID: "B4", Release: supporttable.V161, Kind: supporttable.KindError, Issue: "#1351",
		Summary: "With `database/sql`, an array column cannot be scanned into a `string` or a `[]byte` on a query with arguments, because the driver returns it as a `[]driver.Value`. Scan it into an `any` and read the `[]driver.Value`, or cast it to text in the query (`SELECT col::text`). Whether an array comes back as a Go slice or as the text literal also depends on whether the query had arguments.",
		Error:   "sql: Scan error on column index 0, name \"c\": unsupported Scan, storing driver.Value type []driver.Value into type *string",
		Match:   "unsupported Scan, storing driver.Value type []driver.Value"},
	{ID: "B4P", Release: supporttable.V161, Kind: supporttable.KindError, Issue: "#1351",
		Summary: "With the native `Pool`, an array column cannot be scanned into a `string` on a query with arguments. Scan it into an `any`, or cast it to text in the query (`SELECT col::text`). A `*[]byte` keeps the binary bytes, as for every type.",
		Error:   "celeris-postgres: column 0: celeris-postgres: scan: cannot convert array to string; scan into *any or cast ::text",
		Match:   "cannot convert array to string"},
	{ID: "B6P", Release: supporttable.V161, Kind: supporttable.KindError,
		Summary: "The native `Pool` rejects `sql.Null*`, `driver.Valuer`, defined types, pointers, `json.RawMessage`, `int16`, `uint8`, `uint32` and `uint64` as arguments, because it does not use the conversion `database/sql` applies (`database/sql` converts them since v1.6.0). Pass the plain value instead, or use `database/sql`.",
		Error:   "celeris-postgres: encode arg 1: celeris-postgres: unsupported argument type sql.NullString; convert to bool/int64/float64/string/[]byte/time.Time or register a codec",
		Match:   "unsupported argument type"},
	{ID: "B8", Release: supporttable.V161, Kind: supporttable.KindError,
		Summary: "Go slices (`[]string`, `[]int64`) are not accepted as array arguments. Pass the PostgreSQL array text, such as `{a,b}`, as a `string`. The native `Pool` words the error as `celeris-postgres: encode arg 1: ... unsupported argument type []string`.",
		Error:   "sql: converting argument $1 type: unsupported type []string, a slice of string",
		Match:   "unsupported"},
	{ID: "B9", Release: supporttable.V161, Kind: supporttable.KindError,
		Summary: "A `time.Time` cannot be passed to a `time` column, and a `time.Time` before year 1 cannot be passed to `timestamptz`: the driver sends it as RFC 3339 text and the server rejects it (SQLSTATE 22007 for `time`, 22009 for `timestamptz`). Pass the value as a `string`.",
		Error:   "ERROR: invalid input syntax for type time: \"2025-01-15T12:34:56.789123Z\" (SQLSTATE 22007)",
		Match:   "SQLSTATE 220"},
	{ID: "B11", Release: supporttable.V161, Kind: supporttable.KindError,
		Summary: "A `[16]byte` array is not accepted as a uuid argument. Pass the uuid as a `string`, or the 16 bytes as a `[]byte`. The native `Pool` words the error as `celeris-postgres: encode arg 1: ... unsupported argument type [16]uint8`.",
		Error:   "sql: converting argument $1 type: unsupported type [16]uint8, a array",
		Match:   "unsupported"},
	{ID: "B12", Release: supporttable.V161, Kind: supporttable.KindError,
		Summary: "A two-dimensional array cannot be read: the driver returns an error for it, whatever the destination, instead of a list of its elements. Read it as text, `SELECT col::text`, until it is supported. A `*[]byte` of the native Pool keeps the binary bytes, as for every type.",
		Error:   "postgres/protocol: multi-dimensional array (2 dimensions) is not supported as a column value; cast it to text in the query (col::text) to read its literal",
		Match:   "multi-dimensional array (2 dimensions) is not supported"},
}
