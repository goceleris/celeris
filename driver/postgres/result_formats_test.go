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

// manyCols is n columns of int4 with a point at every index in pointAt.
func manyCols(n int, pointAt ...int) []fakeCol {
	cols := make([]fakeCol, n)
	for i := range cols {
		cols[i] = cellInt4()
		if slices.Contains(pointAt, i) {
			cols[i] = cellPoint()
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
	many[7], many[119] = col(oidPoint), col(oidMoney)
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
		{"one text column", []protocol.ColumnDesc{col(oidPoint)}, []int16{0}},
		{"mixed", []protocol.ColumnDesc{col(protocol.OIDInt4), col(oidPoint), col(protocol.OIDText), col(oidMoney)}, []int16{1, 0, 1, 0}},
		{"all text", []protocol.ColumnDesc{col(oidPoint), col(oidNumArr), col(790)}, []int16{0, 0, 0}},
		{"types with a codec stay binary", []protocol.ColumnDesc{col(protocol.OIDNumeric), col(protocol.OIDTimestamptz), col(protocol.OIDUUID), col(protocol.OIDJSONB), col(protocol.OIDInt4Arr), col(protocol.OIDDate)}, []int16{1}},
		{"an unlisted OID stays binary", []protocol.ColumnDesc{col(oidEnumUser), col(oidPoint)}, []int16{1, 0}},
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
	mixed := []fakeCol{cellInt4(), cellPoint(), cellText(), cellMoney(), cellNumArr(), cellEnum()}
	many := manyCols(120, 7, 119)
	manyWant := slices.Repeat([]int16{1}, 120)
	manyWant[7], manyWant[119] = 0, 0
	for _, tc := range []struct {
		name  string
		cols  []fakeCol
		codes []int16
	}{
		{"one binary column", []fakeCol{cellInt4()}, []int16{1}},
		{"one text column", []fakeCol{cellPoint()}, []int16{0}},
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
				if c.oid != oidPoint && c.oid != oidMoney && c.oid != oidNumArr {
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
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4(), cellPoint()} })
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
// now point (a schema change between the two) comes back in text, for the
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

	s.setCols(func(string) []fakeCol { return []fakeCol{cellPoint()} })
	s.lose(ps.prep.Name)
	rows, err = ps.QueryContext(ctx, oneArg)
	dest, _ := drainOne(t, rows, err)
	wantCodes(t, "after the re-prepare", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "(1,2)" {
		t.Errorf("after the re-prepare: %q, want the text of the point", dest[0])
	}
	if s.parseCount() != 2 {
		t.Errorf("parses = %d, want 2 (prepare and re-prepare)", s.parseCount())
	}
	// The statement handle and the cache both hold the new formats.
	rows, err = ps.QueryContext(ctx, oneArg)
	dest, _ = drainOne(t, rows, err)
	wantCodes(t, "next call of the handle", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "(1,2)" {
		t.Errorf("next call of the handle: %q, want the text of the point", dest[0])
	}
	rows, err = c.QueryContext(ctx, q, oneArg)
	dest, _ = drainOne(t, rows, err)
	wantCodes(t, "cached call", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "(1,2)" {
		t.Errorf("cached call: %q, want the text of the point", dest[0])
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

	s.setCols(func(string) []fakeCol { return []fakeCol{cellPoint()} })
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
	if got, _ := dest[0].([]byte); string(got) != "(1,2)" {
		t.Errorf("after 0A000: %q, want the text of the point", dest[0])
	}
	if s.parseCount() != 2 {
		t.Errorf("parses = %d, want 2", s.parseCount())
	}
}

// openFormatConnDirect is openFormatConn for a connection that bypasses the
// event loop (the direct path of a pool without WithStreaming).
func openFormatConnDirect(t *testing.T, s *fakeFormatServer, autoCache bool, cacheSize int) (*pgConn, context.Context) {
	t.Helper()
	host, port := startFakeFormatPG(t, s)
	dsn := DSN{Host: host, Port: port, User: "u", Options: Options{SSLMode: "disable", StatementCacheSize: cacheSize, AutoCacheStatements: autoCache}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	c, err := dialDirectConn(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, ctx
}

// The cold-cache sibling of the test above: the first call on a connection
// prepares the statement, and a schema change that commits between that Parse
// and the call's Bind makes the server answer the Bind with SQLSTATE 0A000. The
// call returns the error (the race is real: Parse and Bind are two requests),
// and the statement is dropped exactly as on a cache hit: it is not cached
// after the call, the next call prepares it again and succeeds, and the
// connection fails once, not twice. The event loop and the direct path run the
// same branch.
func TestResultFormatsFreshStatementPlanChangedDropsTheStatement(t *testing.T) {
	q := "SELECT c FROM t WHERE id = $1"
	for _, tc := range []struct {
		name string
		open func(*testing.T, *fakeFormatServer, bool, int) (*pgConn, context.Context)
	}{
		{"loop", openFormatConn},
		{"direct", openFormatConnDirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4()} })
			c, ctx := tc.open(t, s, true, 16)

			// The description of the first Parse is int4; the Bind then meets the
			// new type.
			s.failNextAny("0A000")
			rows, err := c.QueryContext(ctx, q, oneArg)
			if !isCachedPlanChanged(err) {
				t.Fatalf("first call: got %v, want the 0A000 error", err)
			}
			if rows != nil {
				_ = rows.Close()
			}
			s.setCols(func(string) []fakeCol { return []fakeCol{cellPoint()} })
			failures := 1
			if _, ok := c.stmtCache.get(q); ok {
				t.Error("the statement is still cached after the 0A000 of its first call")
			}

			// The calls after it: the first of them prepares the query again and
			// every one reads the point in text.
			for i := range 3 {
				rows, err := c.QueryContext(ctx, q, oneArg)
				if isCachedPlanChanged(err) {
					failures++
					t.Errorf("call %d after the failure: got %v, want a success", i+2, err)
					continue
				}
				dest, _ := drainOne(t, rows, err)
				wantCodes(t, "after the 0A000", s.lastBind(t), []int16{0})
				if got, _ := dest[0].([]byte); string(got) != "(1,2)" {
					t.Errorf("call %d after the failure: %q, want the text of the point", i+2, dest[0])
				}
				if i == 0 && s.parseCount() != 2 {
					t.Errorf("parses = %d after the call that follows the failure, want 2 (prepare and prepare again)", s.parseCount())
				}
			}
			if failures > 1 {
				t.Errorf("the connection failed %d times with 0A000, want at most one", failures)
			}
			if s.parseCount() != 2 {
				t.Errorf("parses = %d, want 2", s.parseCount())
			}
		})
	}
}

// The same for a write: an INSERT ... RETURNING run through Exec is auto-cached
// like a query, and the server answers its Bind with 0A000 when the plan's
// result type changed under it. Fresh or cached, the statement is dropped by
// the call that meets the error, so the connection fails once.
func TestExecFreshStatementPlanChangedDropsTheStatement(t *testing.T) {
	q := "INSERT INTO t (c) VALUES ($1) RETURNING c"
	for _, tc := range []struct {
		name string
		open func(*testing.T, *fakeFormatServer, bool, int) (*pgConn, context.Context)
	}{
		{"loop", openFormatConn},
		{"direct", openFormatConnDirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeFormatServer(func(string) []fakeCol { return nil })
			c, ctx := tc.open(t, s, true, 16)

			s.failNextAny("0A000")
			if _, err := c.ExecContext(ctx, q, oneArg); !isCachedPlanChanged(err) {
				t.Fatalf("first call: got %v, want the 0A000 error", err)
			}
			if _, ok := c.stmtCache.get(q); ok {
				t.Error("the statement is still cached after the 0A000 of its first call")
			}
			for i := range 3 {
				if _, err := c.ExecContext(ctx, q, oneArg); err != nil {
					t.Fatalf("call %d after the failure: %v, want a success", i+2, err)
				}
				if i == 0 && s.parseCount() != 2 {
					t.Errorf("parses = %d after the call that follows the failure, want 2", s.parseCount())
				}
			}
			if s.parseCount() != 2 {
				t.Errorf("parses = %d, want 2", s.parseCount())
			}
		})
	}
}

// A cached write that meets 0A000 (ALTER TABLE changed the result type of its
// RETURNING list after it was prepared) is dropped by the call that meets the
// error: the connection fails once, not on every call.
func TestExecCachedPlanChangedDropsTheStatement(t *testing.T) {
	q := "INSERT INTO t (c) VALUES ($1) RETURNING c"
	for _, tc := range []struct {
		name string
		open func(*testing.T, *fakeFormatServer, bool, int) (*pgConn, context.Context)
	}{
		{"loop", openFormatConn},
		{"direct", openFormatConnDirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeFormatServer(func(string) []fakeCol { return nil })
			c, ctx := tc.open(t, s, true, 16)
			if _, err := c.ExecContext(ctx, q, oneArg); err != nil {
				t.Fatal(err)
			}
			prep, ok := c.stmtCache.get(q)
			if !ok {
				t.Fatal("the statement is not cached")
			}
			s.failAlways(prep.Name, "0A000")
			failures := 0
			for i := range 4 {
				_, err := c.ExecContext(ctx, q, oneArg)
				switch {
				case isCachedPlanChanged(err):
					failures++
					if _, ok := c.stmtCache.get(q); ok {
						t.Errorf("call %d: the statement is still cached after its 0A000", i+1)
					}
				case err != nil:
					t.Fatalf("call %d: %v", i+1, err)
				}
			}
			if failures != 1 {
				t.Errorf("%d calls failed with 0A000, want 1 (the call that met it)", failures)
			}
			if s.parseCount() != 2 {
				t.Errorf("parses = %d, want 2 (prepare and prepare again)", s.parseCount())
			}
		})
	}
}

// A Prepare handle whose server copy is lost prepares the statement again and
// caches it; when that fresh statement meets 0A000 (a schema change between its
// Parse and Bind) it is dropped like any other fresh statement, and the handle
// prepares it again on its next call.
func TestPreparedHandleReprepareMeetsPlanChanged(t *testing.T) {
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

	s.failNext(ps.prep.Name, "26000")
	s.failNext(ps.prep.Name, "0A000")
	if _, err := ps.QueryContext(ctx, oneArg); !isCachedPlanChanged(err) {
		t.Fatalf("got %v, want the 0A000 error", err)
	}
	if _, ok := c.stmtCache.get(q); ok {
		t.Error("the statement prepared again is still cached after its 0A000")
	}
	if s.parseCount() != 2 {
		t.Errorf("parses = %d, want 2", s.parseCount())
	}
}

// The same for a write run through a Prepare handle.
func TestPreparedHandleExecReprepareMeetsPlanChanged(t *testing.T) {
	q := "INSERT INTO t (c) VALUES ($1) RETURNING c"
	s := newFakeFormatServer(func(string) []fakeCol { return nil })
	c, ctx := openFormatConn(t, s, true, 16)
	st, err := c.PrepareContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	ps := st.(*pgStmt)
	if _, err := ps.ExecContext(ctx, oneArg); err != nil {
		t.Fatal(err)
	}

	s.failNext(ps.prep.Name, "26000")
	s.failNext(ps.prep.Name, "0A000")
	if _, err := ps.ExecContext(ctx, oneArg); !isCachedPlanChanged(err) {
		t.Fatalf("got %v, want the 0A000 error", err)
	}
	if _, ok := c.stmtCache.get(q); ok {
		t.Error("the statement prepared again is still cached after its 0A000")
	}
	if s.parseCount() != 2 {
		t.Errorf("parses = %d, want 2", s.parseCount())
	}
}

// A Prepare handle and the cached path share one server statement. When the
// cached path meets 0A000 and drops it (the cache entry and the server's copy),
// the handle's next call finds the name closed (26000), prepares the query again
// under its name and succeeds, and the cache holds that statement again: the
// handle fails never, the connection fails once.
func TestPreparedHandleRecoversAfterTheCachedPathDropsTheStatement(t *testing.T) {
	t.Run("exec", func(t *testing.T) {
		q := "INSERT INTO t (c) VALUES ($1) RETURNING c"
		s := newFakeFormatServer(func(string) []fakeCol { return nil })
		c, ctx := openFormatConn(t, s, true, 16)
		st, err := c.PrepareContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		ps := st.(*pgStmt)
		if _, err := ps.ExecContext(ctx, oneArg); err != nil {
			t.Fatal(err)
		}
		if cached, ok := c.stmtCache.get(q); !ok || cached != ps.prep {
			t.Fatal("the handle and the cache do not share the statement")
		}

		s.failNext(ps.prep.Name, "0A000")
		if _, err := c.ExecContext(ctx, q, oneArg); !isCachedPlanChanged(err) {
			t.Fatalf("cached call: got %v, want the 0A000 error", err)
		}
		if _, ok := c.stmtCache.get(q); ok {
			t.Fatal("the statement is still cached after the 0A000")
		}
		if _, err := ps.ExecContext(ctx, oneArg); err != nil {
			t.Fatalf("the handle after the drop: %v, want a success", err)
		}
		if s.parseCount() != 2 {
			t.Errorf("parses = %d, want 2 (prepare and the handle's prepare again)", s.parseCount())
		}
		if cached, ok := c.stmtCache.get(q); !ok || cached.Name != ps.prep.Name {
			t.Error("the statement the handle prepared again is not cached")
		}
		if _, err := c.ExecContext(ctx, q, oneArg); err != nil {
			t.Fatalf("the cached path after the handle: %v", err)
		}
		if s.parseCount() != 2 {
			t.Errorf("parses = %d, want 2", s.parseCount())
		}
	})
	t.Run("query", func(t *testing.T) {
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

		s.setCols(func(string) []fakeCol { return []fakeCol{cellPoint()} })
		s.failNext(ps.prep.Name, "0A000")
		if _, err := c.QueryContext(ctx, q, oneArg); !isCachedPlanChanged(err) {
			t.Fatalf("cached call: got %v, want the 0A000 error", err)
		}
		rows, err = ps.QueryContext(ctx, oneArg)
		dest, _ := drainOne(t, rows, err)
		wantCodes(t, "the handle after the drop", s.lastBind(t), []int16{0})
		if got, _ := dest[0].([]byte); string(got) != "(1,2)" {
			t.Errorf("the handle after the drop: %q, want the text of the point", dest[0])
		}
		if s.parseCount() != 2 {
			t.Errorf("parses = %d, want 2", s.parseCount())
		}
		rows, err = c.QueryContext(ctx, q, oneArg)
		drainOne(t, rows, err)
		if s.parseCount() != 2 {
			t.Errorf("parses = %d after the cached path, want 2", s.parseCount())
		}
	})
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
	s.setCols(func(string) []fakeCol { return []fakeCol{cellMoney()} })
	rows, err = c.QueryContext(ctx, qa, oneArg) // prepared again
	dest, _ := drainOne(t, rows, err)
	wantCodes(t, "qa after", s.lastBind(t), []int16{0})
	if got, _ := dest[0].([]byte); string(got) != "$1.00" {
		t.Errorf("qa after: %q, want the text of the money", dest[0])
	}
}

// Through the native Pool and database/sql, a column of a type without a codec
// scans into a string as the server's text on the cached path; the unnamed path
// (auto_cache_statements=false) still asks for binary and keeps its error and
// its raw bytes.
func TestResultFormatsThroughPoolAndDatabaseSQL(t *testing.T) {
	s := newFakeFormatServer(func(string) []fakeCol { return []fakeCol{cellInt4(), cellPoint()} })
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
				if cached && (err != nil || n != 7 || str != "(1,2)") {
					t.Errorf("cached: n=%d str=%q err=%v, want 7 and the text", n, str, err)
				}
				if !cached && (err == nil || !strings.Contains(err.Error(), "point")) {
					t.Errorf("unnamed: str=%q err=%v, want the error naming point", str, err)
				}
				var b []byte
				if err := p.QueryRow(ctx, q, 1).Scan(new(int64), &b); err != nil {
					t.Fatal(err)
				}
				want := map[bool][]byte{true: cellPoint().text, false: cellPoint().bin}[cached]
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
				want := cellPoint().text
				if !cached {
					want = cellPoint().bin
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
			if str != string(cellPoint().text) {
				t.Errorf("prepared: *string %q, want the text", str)
			}
		})
	}
}
