package postgres

import (
	"context"
	"database/sql"
	"net"
	"testing"
)

// The per-execute cost of a cached or prepared query, native and through
// database/sql, with columns that all have a codec (binary) and with a point
// column that has none (text since the result formats are chosen per column).
// The result formats are computed when the statement is prepared, so the two
// shapes must allocate the same as before. The file uses only API that exists
// on main as well, so one copy runs against both trees:
//
//	go test -c -o new.test ./driver/postgres && (on main) go test -c -o main.test
//	./main.test -test.run '^$' -test.bench ResultFormats -test.count 10
func fmtBenchCols(uncoded bool) []fakeCol {
	cols := []fakeCol{cellInt4(), cellText(), cellInt4(), cellInt4()}
	if uncoded {
		cols[2] = cellPoint()
	}
	return cols
}

func fmtBenchDSN(b *testing.B, uncoded bool) string {
	s := newFakeFormatServer(func(string) []fakeCol { return fmtBenchCols(uncoded) })
	host, port := startFakeFormatPG(b, s)
	return "postgres://u@" + net.JoinHostPort(host, port) + "/?sslmode=disable"
}

const fmtBenchQuery = "SELECT a, b, c, d FROM t WHERE id = $1"

func benchResultFormatsNative(b *testing.B, uncoded bool) {
	p, err := Open(fmtBenchDSN(b, uncoded), WithMaxOpen(1))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	ctx := context.Background()
	var n1, n3, n4 int64
	var s string
	var raw []byte
	scan := func() error {
		if uncoded {
			return p.QueryRow(ctx, fmtBenchQuery, 1).Scan(&n1, &s, &raw, &n4)
		}
		return p.QueryRow(ctx, fmtBenchQuery, 1).Scan(&n1, &s, &n3, &n4)
	}
	if err := scan(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := scan(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResultFormatsNativeCodecs(b *testing.B)  { benchResultFormatsNative(b, false) }
func BenchmarkResultFormatsNativeUncoded(b *testing.B) { benchResultFormatsNative(b, true) }

func benchResultFormatsSQL(b *testing.B, uncoded, prepared bool) {
	db, err := sql.Open(DriverName, fmtBenchDSN(b, uncoded))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	var st *sql.Stmt
	if prepared {
		if st, err = db.PrepareContext(ctx, fmtBenchQuery); err != nil {
			b.Fatal(err)
		}
		defer func() { _ = st.Close() }()
	}
	var n1, n3, n4 int64
	var s, u string
	scan := func() error {
		var row *sql.Row
		if prepared {
			row = st.QueryRowContext(ctx, 1)
		} else {
			row = db.QueryRowContext(ctx, fmtBenchQuery, 1)
		}
		if uncoded {
			return row.Scan(&n1, &s, &u, &n4)
		}
		return row.Scan(&n1, &s, &n3, &n4)
	}
	if err := scan(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := scan(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResultFormatsSQLCodecs(b *testing.B)  { benchResultFormatsSQL(b, false, false) }
func BenchmarkResultFormatsSQLUncoded(b *testing.B) { benchResultFormatsSQL(b, true, false) }
func BenchmarkResultFormatsSQLPreparedCodecs(b *testing.B) {
	benchResultFormatsSQL(b, false, true)
}
func BenchmarkResultFormatsSQLPreparedUncoded(b *testing.B) {
	benchResultFormatsSQL(b, true, true)
}

// A column of a type the driver decodes in the stack with the decoders (inet),
// read as an any (native) and as a string (database/sql), which every tree
// accepts: main returns the wire bytes, the text-result tree the server's text,
// the decoders tree the decoded text.
func fmtBenchDecodedDSN(b *testing.B) string {
	s := newFakeFormatServer(func(string) []fakeCol {
		return []fakeCol{cellInt4(), cellText(), cellInet(), cellInt4()}
	})
	host, port := startFakeFormatPG(b, s)
	return "postgres://u@" + net.JoinHostPort(host, port) + "/?sslmode=disable"
}

func BenchmarkResultFormatsNativeDecoded(b *testing.B) {
	p, err := Open(fmtBenchDecodedDSN(b), WithMaxOpen(1))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	ctx := context.Background()
	var n1, n4 int64
	var s string
	var v any
	scan := func() error { return p.QueryRow(ctx, fmtBenchQuery, 1).Scan(&n1, &s, &v, &n4) }
	if err := scan(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := scan(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResultFormatsSQLDecoded(b *testing.B) {
	db, err := sql.Open(DriverName, fmtBenchDecodedDSN(b))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	var n1, n4 int64
	var s, u string
	scan := func() error { return db.QueryRowContext(ctx, fmtBenchQuery, 1).Scan(&n1, &s, &u, &n4) }
	if err := scan(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := scan(); err != nil {
			b.Fatal(err)
		}
	}
}
