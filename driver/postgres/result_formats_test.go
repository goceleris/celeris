package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/internal/eventloop"
	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// manyCols is n columns of int4 with an inet at every index in inetAt.
func manyCols(n int, inetAt ...int) []fakeCol {
	cols := make([]fakeCol, n)
	for i := range cols {
		cols[i] = cellInt4()
		if slices.Contains(inetAt, i) {
			cols[i] = cellInet()
		}
		cols[i].name = fmt.Sprintf("c%d", i)
	}
	return cols
}

// cols1 is a one-column description of type oid.
func cols1(oid uint32) []protocol.ColumnDesc { return []protocol.ColumnDesc{{TypeOID: oid}} }

func TestResultFormatsFor(t *testing.T) {
	col := func(oid uint32) protocol.ColumnDesc { return protocol.ColumnDesc{TypeOID: oid} }
	many := make([]protocol.ColumnDesc, 120)
	for i := range many {
		many[i] = col(protocol.OIDInt4)
	}
	many[7], many[119] = col(oidInet), col(oidInterval)
	wantMany := slices.Repeat([]int16{protocol.FormatBinary}, 120)
	wantMany[7], wantMany[119] = protocol.FormatText, protocol.FormatText

	for _, tc := range []struct {
		name string
		cols []protocol.ColumnDesc
		want []int16
	}{
		{"nil columns", nil, []int16{1}},
		{"zero columns", []protocol.ColumnDesc{}, []int16{1}},
		{"one binary column", []protocol.ColumnDesc{col(protocol.OIDInt4)}, []int16{1}},
		{"one text column", []protocol.ColumnDesc{col(oidInet)}, []int16{0}},
		{"mixed", []protocol.ColumnDesc{col(protocol.OIDInt4), col(oidInet), col(protocol.OIDText), col(oidInterval)}, []int16{1, 0, 1, 0}},
		{"all text", []protocol.ColumnDesc{col(oidInet), col(oidNumArr), col(790)}, []int16{0, 0, 0}},
		{"types with a codec stay binary", []protocol.ColumnDesc{col(protocol.OIDNumeric), col(protocol.OIDTimestamptz), col(protocol.OIDUUID), col(protocol.OIDJSONB), col(protocol.OIDInt4Arr), col(protocol.OIDDate)}, []int16{1}},
		{"an unlisted OID stays binary", []protocol.ColumnDesc{col(oidEnumUser), col(oidInet)}, []int16{1, 0}},
		{"120 columns", many, wantMany},
	} {
		got := resultFormatsFor(tc.cols)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
		// Whatever the vector, a column's format follows it, so the Bind and the
		// decode of the cached columns cannot disagree.
		for i := range tc.cols {
			want := protocol.FormatBinary
			if needsTextResult(tc.cols[i].TypeOID) {
				want = protocol.FormatText
			}
			if resultFormatAt(got, i) != want {
				t.Errorf("%s: column %d has format %d under %v, want %d", tc.name, i, resultFormatAt(got, i), got, want)
			}
		}
	}
	// Without a column that needs text the vector is the shared single code:
	// the same slice for every statement, nothing allocated.
	if a, b := resultFormatsFor([]protocol.ColumnDesc{col(protocol.OIDInt4)}), resultFormatsFor(many[:7]); &a[0] != &b[0] || &a[0] != &binaryResultFormats[0] {
		t.Error("an all-binary statement does not share binaryResultFormats")
	}
	if n := testing.AllocsPerRun(100, func() { _ = resultFormatsFor(many[:7]) }); n != 0 {
		t.Errorf("all-binary resultFormatsFor allocates %v", n)
	}
}

// A codec registered for a listed OID with a binary decoder keeps its column in
// binary; one with only a text decoder is asked for in text.
func TestResultFormatsForRegisteredCodec(t *testing.T) {
	const oid = 4601 // pg_brin_minmax_multi_summary: listed, no codec, no other test reads it
	if c := protocol.LookupOID(oid); !needsTextResult(oid) || (c != nil && c.DecodeBinary != nil) {
		t.Fatalf("OID %d is not a listed type without a binary decoder", oid)
	}
	if _, listed := binaryOnlyTypes[oid]; !listed {
		t.Fatalf("OID %d is not listed", oid)
	}
	cols := []protocol.ColumnDesc{{TypeOID: oid}}
	// The registry has no unregister: a codec with no decoder at all puts the OID
	// back to "asked for in text", which is what the list of types read as text
	// (TestTextResultTypesList) assumes.
	t.Cleanup(func() { protocol.RegisterType(&protocol.TypeCodec{OID: oid, Name: "brin"}) })
	if got := resultFormatsFor(cols); !slices.Equal(got, []int16{protocol.FormatText}) {
		t.Fatalf("no codec: got %v, want text", got)
	}
	decodeText := func(b []byte) (driver.Value, error) { return string(b), nil }
	protocol.RegisterType(&protocol.TypeCodec{OID: oid, Name: "brin", DecodeText: decodeText})
	if got := resultFormatsFor(cols); !slices.Equal(got, []int16{protocol.FormatText}) {
		t.Errorf("a text-only codec: got %v, want text", got)
	}
	protocol.RegisterType(&protocol.TypeCodec{OID: oid, Name: "brin", DecodeText: decodeText, DecodeBinary: decodeText})
	if got := resultFormatsFor(cols); !slices.Equal(got, []int16{protocol.FormatBinary}) {
		t.Errorf("a codec with a binary decoder: got %v, want binary", got)
	}
}

func openFormatConn(t *testing.T, s *fakeFormatServer, autoCache bool, cacheSize int) (*pgConn, context.Context) {
	t.Helper()
	host, port := startFakeFormatPG(t, s)
	prov, err := eventloop.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventloop.Release(prov) })
	dsn := DSN{Host: host, Port: port, User: "u", Options: Options{SSLMode: "disable", StatementCacheSize: cacheSize, AutoCacheStatements: autoCache}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	c, err := dialConn(ctx, prov, nil, dsn, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, ctx
}

var oneArg = []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}

// drainOne reads the single row of rows into dest values and closes it.
func drainOne(t *testing.T, rows driver.Rows, err error) ([]driver.Value, []string) {
	t.Helper()
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	names := rows.Columns()
	dest := make([]driver.Value, len(names))
	if err := rows.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	return dest, names
}

func wantCodes(t *testing.T, label string, got fakeBind, want []int16) {
	t.Helper()
	if !slices.Equal(got.codes, want) {
		t.Errorf("%s: Bind result codes %v, want %v", label, got.codes, want)
	}
}

// The Bind of a cached or prepared statement asks for text in the columns of a
// listed type without a binary decoder and binary in the rest; the unnamed
// statement asks for binary in all. The cells arrive in the format asked for.
func TestResultFormatsInBind(t *testing.T) {
	mixed := []fakeCol{cellInt4(), cellInet(), cellText(), cellInterval(), cellNumArr(), cellEnum()}
	many := manyCols(120, 7, 119)
	manyWant := slices.Repeat([]int16{1}, 120)
	manyWant[7], manyWant[119] = 0, 0
	for _, tc := range []struct {
		name  string
		cols  []fakeCol
		codes []int16
	}{
		{"one binary column", []fakeCol{cellInt4()}, []int16{1}},
		{"one text column", []fakeCol{cellInet()}, []int16{0}},
		{"zero columns", []fakeCol{}, []int16{1}},
		{"mixed", mixed, []int16{1, 0, 1, 0, 0, 1}},
		{"120 columns", many, manyWant},
	} {
		colsFor := func(string) []fakeCol { return tc.cols }
		check := func(t *testing.T, label string, dest []driver.Value, names []string, codes []int16) {
			t.Helper()
			if len(dest) != len(tc.cols) || len(names) != len(tc.cols) {
				t.Fatalf("%s: %d cells, %d names, want %d columns", label, len(dest), len(names), len(tc.cols))
			}
			for i, c := range tc.cols {
				if c.oid != oidInet && c.oid != oidInterval && c.oid != oidNumArr {
					continue
				}
				want := c.text
				if fakeCode(codes, i) == 1 {
					want = c.bin
				}
				got, _ := dest[i].([]byte)
				if !bytes.Equal(got, want) {
					t.Errorf("%s: column %d (oid %d) is %q, want %q", label, i, c.oid, dest[i], want)
				}
			}
		}
		t.Run(tc.name+"/cached", func(t *testing.T) {
			s := newFakeFormatServer(colsFor)
			c, ctx := openFormatConn(t, s, true, 16)
			q := "SELECT * FROM t WHERE id = $1"
			// The first call prepares and runs, the second reuses the statement.
			for i, label := range []string{"first", "second"} {
				rows, err := c.QueryContext(ctx, q, oneArg)
				dest, names := drainOne(t, rows, err)
				wantCodes(t, label, s.lastBind(t), tc.codes)
				check(t, label, dest, names, tc.codes)
				if i == 1 && s.parseCount() != 1 {
					t.Errorf("the statement was parsed %d times, want 1", s.parseCount())
				}
			}
		})
		t.Run(tc.name+"/prepared", func(t *testing.T) {
			s := newFakeFormatServer(colsFor)
			c, ctx := openFormatConn(t, s, true, 16)
			st, err := c.PrepareContext(ctx, "SELECT * FROM t WHERE id = $1")
			if err != nil {
				t.Fatal(err)
			}
			for _, label := range []string{"first", "second"} {
				rows, err := st.(*pgStmt).QueryContext(ctx, oneArg)
				dest, names := drainOne(t, rows, err)
				wantCodes(t, label, s.lastBind(t), tc.codes)
				check(t, label, dest, names, tc.codes)
			}
		})
		t.Run(tc.name+"/unnamed", func(t *testing.T) {
			s := newFakeFormatServer(colsFor)
			c, ctx := openFormatConn(t, s, false, 16)
			rows, err := c.QueryContext(ctx, "SELECT * FROM t WHERE id = $1", oneArg)
			dest, names := drainOne(t, rows, err)
			wantCodes(t, "unnamed", s.lastBind(t), []int16{1})
			check(t, "unnamed", dest, names, []int16{1})
		})
	}
}

// A statement run with Exec asks for no result columns, as before.
func TestResultFormatsExecUnchanged(t *testing.T) {
	s := newFakeFormatServer(func(string) []fakeCol { return nil })
	c, ctx := openFormatConn(t, s, true, 16)
	for range 2 {
		if _, err := c.ExecContext(ctx, "INSERT INTO t(id) VALUES($1)", oneArg); err != nil {
			t.Fatal(err)
		}
		if b := s.lastBind(t); len(b.codes) != 0 {
			t.Errorf("Exec Bind has result codes %v, want none", b.codes)
		}
	}
}

// A statement with no row description at all (an INSERT without RETURNING, run
// as a query) sends the single binary code and returns no columns, on the
// prepared and on the cached path.
func TestResultFormatsNoRowDescription(t *testing.T) {
	s := newFakeFormatServer(func(string) []fakeCol { return nil })
	c, ctx := openFormatConn(t, s, true, 16)
	st, err := c.PrepareContext(ctx, "INSERT INTO t(id) VALUES($1)")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rows, err := st.(*pgStmt).QueryContext(ctx, oneArg)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(rows.Columns()); n != 0 {
			t.Errorf("%d columns, want none", n)
		}
		_ = rows.Close()
		wantCodes(t, "prepared INSERT", s.lastBind(t), []int16{1})
	}
	for range 2 {
		rows, err := c.QueryContext(ctx, "SELECT 1 WHERE $1::int = 0", oneArg)
		if err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		wantCodes(t, "cached, no description", s.lastBind(t), []int16{1})
	}
}

// The formats are computed when the statement is prepared and reused by every
// execution: the cached statement's slice is the one every Bind sends.
func TestResultFormatsComputedOncePerPrepare(t *testing.T) {
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4(), cellInet()} })
	c, ctx := openFormatConn(t, s, true, 16)
	q := "SELECT * FROM t WHERE id = $1"
	for range 3 {
		rows, err := c.QueryContext(ctx, q, oneArg)
		drainOne(t, rows, err)
	}
	prep, ok := c.stmtCache.get(q)
	if !ok || !slices.Equal(prep.ResultFormats, []int16{1, 0}) {
		t.Fatalf("cached statement: ok=%v formats=%v, want [1 0]", ok, prep)
	}
	if got := s.bindLog(); len(got) != 3 || !slices.Equal(got[2].codes, prep.ResultFormats) {
		t.Fatalf("binds %v", got)
	}
	// The execution does not touch the cached slices: a second look is identical.
	before := slices.Clone(prep.ResultFormats)
	rows, err := c.QueryContext(ctx, q, oneArg)
	drainOne(t, rows, err)
	if !slices.Equal(prep.ResultFormats, before) {
		t.Errorf("execution changed the cached formats: %v -> %v", before, prep.ResultFormats)
	}
	for _, col := range prep.Columns {
		if col.FormatCode != 0 {
			t.Errorf("execution wrote a format code into the cached columns: %+v", prep.Columns)
		}
	}
}

// A statement whose server-side copy is lost is prepared again, and the formats
// follow the description the new statement has: a column that was int4 and is
// now inet (a schema change between the two) comes back in text, for the
// explicit statement and its next calls, and for the cache.
func TestResultFormatsRecomputedOnReprepare(t *testing.T) {
	q := "SELECT c FROM t WHERE id = $1"
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4()} })
	c, ctx := openFormatConn(t, s, true, 16)
	st, err := c.PrepareContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	ps := st.(*pgStmt)
	rows, err := ps.QueryContext(ctx, oneArg)
	drainOne(t, rows, err)
	wantCodes(t, "before the change", s.lastBind(t), []int16{1})

	s.setCols(func(string) []fakeCol { return []fakeCol{cellInet()} })
	s.lose(ps.prep.Name)
	rows, err = ps.QueryContext(ctx, oneArg)
	dest, _ := drainOne(t, rows, err)
	wantCodes(t, "after the re-prepare", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "192.168.1.5/24" {
		t.Errorf("after the re-prepare: %q, want the text of the inet", dest[0])
	}
	if s.parseCount() != 2 {
		t.Errorf("parses = %d, want 2 (prepare and re-prepare)", s.parseCount())
	}
	// The statement handle and the cache both hold the new formats.
	rows, err = ps.QueryContext(ctx, oneArg)
	dest, _ = drainOne(t, rows, err)
	wantCodes(t, "next call of the handle", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "192.168.1.5/24" {
		t.Errorf("next call of the handle: %q, want the text of the inet", dest[0])
	}
	rows, err = c.QueryContext(ctx, q, oneArg)
	dest, _ = drainOne(t, rows, err)
	wantCodes(t, "cached call", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "192.168.1.5/24" {
		t.Errorf("cached call: %q, want the text of the inet", dest[0])
	}
}

// The server's SQLSTATE 0A000 for a statement whose result type changed drops
// the cached statement: the call returns the error, the next call prepares the
// statement again and takes the formats of the description it gets then. Another
// error leaves the cache alone.
func TestResultFormatsCachedPlanChangedDropsTheStatement(t *testing.T) {
	q := "SELECT c FROM t WHERE id = $1"
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4()} })
	c, ctx := openFormatConn(t, s, true, 16)
	rows, err := c.QueryContext(ctx, q, oneArg)
	drainOne(t, rows, err)
	prep, _ := c.stmtCache.get(q)

	s.failNext(prep.Name, "23505")
	if _, err := c.QueryContext(ctx, q, oneArg); err == nil {
		t.Fatal("no error")
	}
	if _, ok := c.stmtCache.get(q); !ok || s.parseCount() != 1 {
		t.Fatalf("another error dropped the statement: cached=%v parses=%d", ok, s.parseCount())
	}

	s.setCols(func(string) []fakeCol { return []fakeCol{cellInet()} })
	s.failNext(prep.Name, "0A000")
	if _, err := c.QueryContext(ctx, q, oneArg); !isCachedPlanChanged(err) {
		t.Fatalf("got %v, want the 0A000 error", err)
	}
	if _, ok := c.stmtCache.get(q); ok {
		t.Fatal("the statement is still cached after 0A000")
	}
	rows, err = c.QueryContext(ctx, q, oneArg)
	dest, _ := drainOne(t, rows, err)
	wantCodes(t, "after 0A000", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "192.168.1.5/24" {
		t.Errorf("after 0A000: %q, want the text of the inet", dest[0])
	}
	if s.parseCount() != 2 {
		t.Errorf("parses = %d, want 2", s.parseCount())
	}
}

// A statement evicted from the cache is prepared again by the next call, and
// that prepare computes the formats from the description it gets then.
func TestResultFormatsRecomputedAfterEviction(t *testing.T) {
	qa, qb := "SELECT a FROM t WHERE id = $1", "SELECT b FROM t WHERE id = $1"
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4()} })
	c, ctx := openFormatConn(t, s, true, 1)
	rows, err := c.QueryContext(ctx, qa, oneArg)
	drainOne(t, rows, err)
	wantCodes(t, "qa before", s.lastBind(t), []int16{1})
	rows, err = c.QueryContext(ctx, qb, oneArg) // evicts qa
	drainOne(t, rows, err)
	s.setCols(func(string) []fakeCol { return []fakeCol{cellInterval()} })
	rows, err = c.QueryContext(ctx, qa, oneArg) // prepared again
	dest, _ := drainOne(t, rows, err)
	wantCodes(t, "qa after", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "1 day" {
		t.Errorf("qa after: %q, want the text of the interval", dest[0])
	}
}

// Through the native Pool and database/sql, a column of a type without a codec
// scans into a string as the server's text on the cached path; the unnamed path
// (auto_cache_statements=false) still asks for binary and keeps its error and
// its raw bytes.
func TestResultFormatsThroughPoolAndDatabaseSQL(t *testing.T) {
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4(), cellInet()} })
	host, port := startFakeFormatPG(t, s)
	base := "postgres://u@" + net.JoinHostPort(host, port) + "/?sslmode=disable"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	q := "SELECT n, i FROM t WHERE id = $1"

	for _, cached := range []bool{true, false} {
		dsn := base
		if !cached {
			dsn += "&auto_cache_statements=false"
		}
		name := map[bool]string{true: "cached", false: "unnamed"}[cached]
		t.Run("native/"+name, func(t *testing.T) {
			p, err := Open(dsn, WithMaxOpen(1))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			for range 2 {
				var n int64
				var str string
				err := p.QueryRow(ctx, q, 1).Scan(&n, &str)
				if cached && (err != nil || n != 7 || str != "192.168.1.5/24") {
					t.Errorf("cached: n=%d str=%q err=%v, want 7 and the text", n, str, err)
				}
				if !cached && (err == nil || !strings.Contains(err.Error(), "inet")) {
					t.Errorf("unnamed: str=%q err=%v, want the error naming inet", str, err)
				}
				var b []byte
				if err := p.QueryRow(ctx, q, 1).Scan(new(int64), &b); err != nil {
					t.Fatal(err)
				}
				want := map[bool][]byte{true: cellInet().text, false: cellInet().bin}[cached]
				if !bytes.Equal(b, want) {
					t.Errorf("%s *[]byte: %q, want %q", name, b, want)
				}
			}
		})
		t.Run("database/sql/"+name, func(t *testing.T) {
			db, err := sql.Open(DriverName, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			db.SetMaxOpenConns(1)
			for range 2 {
				var str string
				var ns sql.NullString
				if err := db.QueryRowContext(ctx, q, 1).Scan(new(int64), &str); err != nil {
					t.Fatal(err)
				}
				if err := db.QueryRowContext(ctx, q, 1).Scan(new(int64), &ns); err != nil {
					t.Fatal(err)
				}
				want := cellInet().text
				if !cached {
					want = cellInet().bin
				}
				if str != string(want) || ns.String != string(want) {
					t.Errorf("%s: *string %q NullString %q, want %q", name, str, ns.String, want)
				}
			}
			// An explicit Prepare names its statement whatever the DSN says, so it
			// asks for text as well.
			st, err := db.PrepareContext(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			var str string
			if err := st.QueryRowContext(ctx, 1).Scan(new(int64), &str); err != nil {
				t.Fatal(err)
			}
			if str != string(cellInet().text) {
				t.Errorf("prepared: *string %q, want the text", str)
			}
		})
	}
}
