//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/postgres"
)

// Types the driver has no codec for come back in the binary format on the
// extended protocol, so a *string or *[]byte would receive raw wire bytes. They
// are an error that names the type and says to cast to text when scanned into a
// *string, **string, *sql.NullString or *sql.Null[string]; *[]byte, *any and a custom
// sql.Scanner keep what v1.5.11 returned (the wire bytes), and the text form through a cast works. The
// simple protocol (no arguments) reads text, where the text IS the value.
func TestUncodedTypesIntoStringAreAnError(t *testing.T) {
	cached := openSettingsPool(t, dsnFromEnv(t))
	unnamed := openSettingsPool(t, withParams(dsnFromEnv(t), "auto_cache_statements=false"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, c := range []struct{ typ, lit, text string }{
		{"point", "'(1,2)'", "(1,2)"},
		{"inet[]", "'{10.0.0.1}'", "{10.0.0.1}"},
		{"interval[]", "'{\"1 day\"}'", "{\"1 day\"}"},
		{"numeric[]", "'{1.5,2.50}'", "{1.5,2.50}"},
		{"date[]", "'{2025-01-15}'", "{2025-01-15}"},
		{"timestamptz[]", `'{"2025-01-15 12:00:00+00"}'`, `{"2025-01-15 12:00:00+00"}`},
		{"txid_snapshot", "'10:20:10,14'", "10:20:10,14"},
		{"pg_snapshot", "'10:20:10,14'", "10:20:10,14"},
	} {
		q := "SELECT " + c.lit + "::" + c.typ + " WHERE $1::int = 1"
		// The cached path asks for these columns in text: see
		// TestUncodedTypesOnTheCachedPathAreText. This test keeps the unnamed path.
		for path, pool := range map[string]*postgres.Pool{"unnamed": unnamed} {
			t.Run(c.typ+"/"+path, func(t *testing.T) {
				baseName := strings.TrimSuffix(c.typ, "[]")
				var s string
				err := pool.QueryRow(ctx, q, 1).Scan(&s)
				if err == nil || !strings.Contains(err.Error(), baseName) || !strings.Contains(err.Error(), "::text") {
					t.Errorf("*string: got %q err %v, want an error naming %s and saying to cast to ::text", s, err, c.typ)
				}
				var b []byte
				if err := pool.QueryRow(ctx, q, 1).Scan(&b); err != nil || len(b) == 0 {
					t.Errorf("*[]byte: got %q err %v, want the wire bytes (as v1.5.11)", b, err)
				}
				var a any
				if err := pool.QueryRow(ctx, q, 1).Scan(&a); err != nil {
					t.Errorf("*any: %v", err)
				}
				var ns sql.NullString
				err = pool.QueryRow(ctx, q, 1).Scan(&ns)
				if err == nil || !strings.Contains(err.Error(), baseName) || !strings.Contains(err.Error(), "::text") || ns.Valid {
					t.Errorf("sql.NullString: got %+v err %v, want an error naming %s and saying to cast to ::text", ns, err, c.typ)
				}
				var nt sql.Null[string]
				err = pool.QueryRow(ctx, q, 1).Scan(&nt)
				if err == nil || !strings.Contains(err.Error(), baseName) || !strings.Contains(err.Error(), "::text") || nt.Valid {
					t.Errorf("sql.Null[string]: got %+v err %v, want an error naming %s and saying to cast to ::text", nt, err, c.typ)
				}
				var pp *string
				err = pool.QueryRow(ctx, q, 1).Scan(&pp)
				if err == nil || !strings.Contains(err.Error(), baseName) || !strings.Contains(err.Error(), "::text") || pp != nil {
					t.Errorf("**string: got %v err %v, want an error naming %s and saying to cast to ::text", pp, err, c.typ)
				}
				var cs uncodedCapture
				if err := pool.QueryRow(ctx, q, 1).Scan(&cs); err != nil || len(cs.got) == 0 {
					t.Errorf("custom Scanner: got %q err %v, want the wire bytes (as v1.5.11)", cs.got, err)
				}
				// The cast to text works on every path.
				var txt string
				if err := pool.QueryRow(ctx, "SELECT ("+c.lit+"::"+c.typ+")::text WHERE $1::int = 1", 1).Scan(&txt); err != nil || txt != c.text {
					t.Errorf("::text: got %q err %v, want %q", txt, err, c.text)
				}
			})
		}
		// Simple protocol: the text is the value.
		t.Run(c.typ+"/simple", func(t *testing.T) {
			var s string
			if err := cached.QueryRow(ctx, "SELECT "+c.lit+"::"+c.typ).Scan(&s); err != nil || s != c.text {
				t.Errorf("simple *string: got %q err %v, want %q", s, err, c.text)
			}
		})
	}
}

// uncodedCapture is a custom sql.Scanner that keeps the bytes it is handed.
type uncodedCapture struct{ got []byte }

func (u *uncodedCapture) Scan(v any) error {
	b, _ := v.([]byte)
	u.got = append([]byte(nil), b...)
	return nil
}

// On the cached path (the default for a query with arguments) and the prepared
// path the driver asks the server for these columns in text, so the server's
// own text is the value: a *string, a *[]byte, an *any, a sql.NullString and a
// database/sql destination all get it. The unnamed path (auto_cache_statements=false)
// cannot, its columns are not known before the Bind, and keeps the error for
// *string and the wire bytes for the others (TestUncodedTypesIntoStringAreAnError).
// A column with a codec next to them stays in binary and decodes as before.
func TestUncodedTypesOnTheCachedPathAreText(t *testing.T) {
	dsn := dsnFromEnv(t)
	pool := openSettingsPool(t, dsn)
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, c := range []struct{ typ, lit, text string }{
		{"point", "'(1,2)'", "(1,2)"},
		{"inet[]", "'{10.0.0.1}'", "{10.0.0.1}"},
		{"oid[]", "'{1,4294967295}'", "{1,4294967295}"},
		{"bit(3)", "'101'", "101"},
		{"tsvector", "'a b'", "'a' 'b'"},
		{"int4range", "'[1,10)'", "[1,10)"},
		{"numeric[]", "'{1.5,2.50}'", "{1.5,2.50}"},
		{"date[]", "'{2025-01-15}'", "{2025-01-15}"},
		{"timestamptz[]", `'{"2025-01-15 12:00:00+00"}'`, `{"2025-01-15 12:00:00+00"}`},
		{"txid_snapshot", "'10:20:10,14'", "10:20:10,14"},
		{"pg_snapshot", "'10:20:10,14'", "10:20:10,14"},
	} {
		// A codec column on each side of the uncoded one, and a second one at the end:
		// the vector is per column.
		q := "SELECT 7::int4, " + c.lit + "::" + c.typ + ", 'x'::text, " + c.lit + "::" + c.typ + " WHERE $1::int = 1"
		t.Run(c.typ+"/"+c.text, func(t *testing.T) {
			var n int64
			var s, last string
			var txt string
			if err := pool.QueryRow(ctx, q, 1).Scan(&n, &s, &txt, &last); err != nil || n != 7 || s != c.text || txt != "x" || last != c.text {
				t.Errorf("native *string: n=%d %q %q %q err %v, want 7 and the text %q", n, s, txt, last, err, c.text)
			}
			var b []byte
			var a any
			if err := pool.QueryRow(ctx, q, 1).Scan(&n, &b, &txt, &a); err != nil || string(b) != c.text {
				t.Errorf("native *[]byte: %q err %v, want the text %q", b, err, c.text)
			}
			if got, _ := a.([]byte); string(got) != c.text {
				t.Errorf("native *any: %#v, want the text %q as []byte", a, c.text)
			}
			// The destinations that were an error (sql.NullString, sql.Null[string],
			// **string) or the wire bytes (a custom Scanner) on the cached path
			// before the columns were asked for in text now get the text, native.
			var pns sql.NullString
			if err := pool.QueryRow(ctx, q, 1).Scan(&n, &pns, &txt, &last); err != nil || !pns.Valid || pns.String != c.text {
				t.Errorf("native sql.NullString: %+v err %v, want the text %q", pns, err, c.text)
			}
			var pnt sql.Null[string]
			if err := pool.QueryRow(ctx, q, 1).Scan(&n, &pnt, &txt, &last); err != nil || !pnt.Valid || pnt.V != c.text {
				t.Errorf("native sql.Null[string]: %+v err %v, want the text %q", pnt, err, c.text)
			}
			var pp *string
			if err := pool.QueryRow(ctx, q, 1).Scan(&n, &pp, &txt, &last); err != nil || pp == nil || *pp != c.text {
				t.Errorf("native **string: %v err %v, want the text %q", pp, err, c.text)
			}
			var cs uncodedCapture
			if err := pool.QueryRow(ctx, q, 1).Scan(&n, &cs, &txt, &last); err != nil || string(cs.got) != c.text {
				t.Errorf("native custom Scanner: %q err %v, want the text %q", cs.got, err, c.text)
			}
			var ns sql.NullString
			if err := db.QueryRowContext(ctx, q, 1).Scan(&n, &s, &txt, &ns); err != nil || s != c.text || !ns.Valid || ns.String != c.text {
				t.Errorf("database/sql: *string %q NullString %+v err %v, want the text %q", s, ns, err, c.text)
			}
			// An explicit Prepare reads the same.
			st, err := db.PrepareContext(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			s = ""
			if err := st.QueryRowContext(ctx, 1).Scan(&n, &s, &txt, &last); err != nil || n != 7 || s != c.text || last != c.text {
				t.Errorf("prepared: n=%d %q %q err %v, want the text %q", n, s, last, err, c.text)
			}
		})
	}
}

// The eight types with a binary-to-text codec (time, timetz, interval, inet,
// cidr, macaddr, macaddr8, oid) are asked for in binary on every path, so the
// cached, the prepared and the unnamed path (auto_cache_statements=false)
// return the same: a *string and a database/sql *string the server's text, an
// *any the same text as a string (oid: an int64), and a native *[]byte the
// value's wire bytes, as in v1.5.11 and as for int4 or numeric. The simple
// protocol returns the server's text, which the type's text decoder turns into
// the same value: a *string is the text, an *any the same string (oid: the same
// int64) as with arguments, and a *[]byte the text.
func TestTextCodecTypesIntoString(t *testing.T) {
	cached := openSettingsPool(t, dsnFromEnv(t))
	unnamed := openSettingsPool(t, withParams(dsnFromEnv(t), "auto_cache_statements=false"))
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, c := range []struct {
		typ, lit, text string
		anyWant        any
		wireLen        int
	}{
		{"oid", "4294967295", "4294967295", int64(4294967295), 4},
		{"time", "'12:34:56.789'", "12:34:56.789", "12:34:56.789", 8},
		{"timetz", "'12:34:56.789+05:30'", "12:34:56.789+05:30", "12:34:56.789+05:30", 12},
		{"inet", "'192.168.1.5/24'", "192.168.1.5/24", "192.168.1.5/24", 8},
		{"inet", "'10.0.0.1/32'", "10.0.0.1", "10.0.0.1", 8},
		{"inet", "'::1'", "::1", "::1", 20},
		{"cidr", "'10.0.0.0/8'", "10.0.0.0/8", "10.0.0.0/8", 8},
		{"cidr", "'10.0.0.1/32'", "10.0.0.1/32", "10.0.0.1/32", 8},
		{"macaddr", "'08:00:2b:01:02:03'", "08:00:2b:01:02:03", "08:00:2b:01:02:03", 6},
		{"macaddr8", "'08:00:2b:01:02:03:04:05'", "08:00:2b:01:02:03:04:05", "08:00:2b:01:02:03:04:05", 8},
		{"interval", "'1 year 2 mons -3 days 04:05:06.789'", "1 year 2 mons -3 days +04:05:06.789", "1 year 2 mons -3 days +04:05:06.789", 16},
	} {
		q := "SELECT " + c.lit + "::" + c.typ + " WHERE $1::int = 1"
		for path, pool := range map[string]*postgres.Pool{"cached": cached, "unnamed": unnamed} {
			t.Run(c.typ+"/"+c.lit+"/"+path, func(t *testing.T) {
				var s string
				if err := pool.QueryRow(ctx, q, 1).Scan(&s); err != nil || s != c.text {
					t.Errorf("*string: got %q err %v, want %q", s, err, c.text)
				}
				var b []byte
				if err := pool.QueryRow(ctx, q, 1).Scan(&b); err != nil || len(b) != c.wireLen || (c.typ != "oid" && string(b) == c.text) {
					t.Errorf("*[]byte: got %q (%d bytes) err %v, want the %d wire bytes (as v1.5.11)", b, len(b), err, c.wireLen)
				}
				var a any
				if err := pool.QueryRow(ctx, q, 1).Scan(&a); err != nil || a != c.anyWant {
					t.Errorf("*any: got %#v err %v, want %#v", a, err, c.anyWant)
				}
			})
		}
		t.Run(c.typ+"/"+c.lit+"/database-sql", func(t *testing.T) {
			var s string
			if err := db.QueryRowContext(ctx, q, 1).Scan(&s); err != nil || s != c.text {
				t.Errorf("database/sql *string: got %q err %v, want %q", s, err, c.text)
			}
		})
		t.Run(c.typ+"/"+c.lit+"/simple", func(t *testing.T) {
			var s string
			if err := cached.QueryRow(ctx, "SELECT "+c.lit+"::"+c.typ).Scan(&s); err != nil || s != c.text {
				t.Errorf("simple *string: got %q err %v, want %q", s, err, c.text)
			}
			var a any
			if err := cached.QueryRow(ctx, "SELECT "+c.lit+"::"+c.typ).Scan(&a); err != nil {
				t.Fatalf("simple *any: %v", err)
			}
			if a != c.anyWant {
				t.Errorf("simple *any: got %#v, want %#v, the value a query with arguments gives", a, c.anyWant)
			}
			var b []byte
			if err := cached.QueryRow(ctx, "SELECT "+c.lit+"::"+c.typ).Scan(&b); err != nil || string(b) != c.text {
				t.Errorf("simple *[]byte: got %q err %v, want the server's text %q", b, err, c.text)
			}
		})
	}
}

// Statements with no columns, one column and many columns run on the cached and
// prepared paths: the result formats cover every column count.
func TestResultFormatsColumnCounts(t *testing.T) {
	pool := openSettingsPool(t, dsnFromEnv(t))
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// No columns: a SELECT with an empty list, and a write run through Query.
	for range 2 {
		rows, err := pool.QueryContext(ctx, "SELECT WHERE $1::int = 1", 1)
		if err != nil {
			t.Fatalf("zero-column SELECT: %v", err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil || n != 1 {
			t.Errorf("zero-column SELECT: %d rows, err %v, want 1 row", n, err)
		}
		rows.Close()
	}
	// One column of an uncoded type and one column of a coded type.
	var s string
	var n int64
	for range 2 {
		if err := pool.QueryRow(ctx, "SELECT '(10,1)'::point WHERE $1::int = 1", 1).Scan(&s); err != nil || s != "(10,1)" {
			t.Errorf("one point column: %q err %v", s, err)
		}
		if err := pool.QueryRow(ctx, "SELECT 5::int4 WHERE $1::int = 1", 1).Scan(&n); err != nil || n != 5 {
			t.Errorf("one int4 column: %d err %v", n, err)
		}
	}
	// 150 columns, a point at three of them.
	var sel strings.Builder
	sel.WriteString("SELECT ")
	for i := range 150 {
		if i > 0 {
			sel.WriteString(", ")
		}
		if i == 0 || i == 77 || i == 149 {
			sel.WriteString("'(10," + strconv.Itoa(i%250) + ")'::point")
		} else {
			sel.WriteString(strconv.Itoa(i) + "::int4")
		}
	}
	sel.WriteString(" WHERE $1::int = 1")
	for _, run := range []string{"native", "database/sql", "prepared"} {
		vals := make([]any, 150)
		dest := make([]any, 150)
		for i := range dest {
			dest[i] = &vals[i]
		}
		var err error
		switch run {
		case "native":
			err = pool.QueryRow(ctx, sel.String(), 1).Scan(dest...)
		case "database/sql":
			err = db.QueryRowContext(ctx, sel.String(), 1).Scan(dest...)
		case "prepared":
			var st *sql.Stmt
			if st, err = db.PrepareContext(ctx, sel.String()); err == nil {
				err = st.QueryRowContext(ctx, 1).Scan(dest...)
				_ = st.Close()
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", run, err)
		}
		for i := range vals {
			if i == 0 || i == 77 || i == 149 {
				if got, _ := vals[i].([]byte); string(got) != "(10,"+strconv.Itoa(i%250)+")" {
					t.Errorf("%s: column %d is %#v, want the text of the point", run, i, vals[i])
				}
			} else if vals[i] != int64(i) {
				t.Errorf("%s: column %d is %#v, want %d", run, i, vals[i], i)
			}
		}
	}
}

// A NULL of such a type is a NULL, not an error, and a multi-dimensional array
// is a clear error, not a flattened one.
func TestUncodedTypesNullAndMultiDimArray(t *testing.T) {
	pool := openSettingsPool(t, dsnFromEnv(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := "STALE"
	if err := pool.QueryRow(ctx, "SELECT NULL::interval WHERE $1::int = 1", 1).Scan(&s); err != nil || s != "" {
		t.Errorf("NULL interval into *string: got %q err %v, want \"\"", s, err)
	}
	ns := sql.NullString{String: "STALE", Valid: true}
	if err := pool.QueryRow(ctx, "SELECT NULL::interval WHERE $1::int = 1", 1).Scan(&ns); err != nil || ns.Valid {
		t.Errorf("NULL interval into sql.NullString: got %+v err %v, want Valid=false", ns, err)
	}
	var a any
	err := pool.QueryRow(ctx, "SELECT ARRAY[[1,2],[3,4]]::int4[] WHERE $1::int = 1", 1).Scan(&a)
	if err == nil || !strings.Contains(err.Error(), "multi-dimensional") {
		t.Errorf("2-D array: got %v err %v, want a multi-dimensional error", a, err)
	}
}

// A result large enough to stream (the event loop streams from 64 rows on, and
// always from 1000 rows on) carries the same text. CELERIS_CONFORMANCE_ENGINE
// and CELERIS_CONFORMANCE_STREAMING run the suite on the event loop, where the
// native Pool and database/sql both stream; the 50-row result is the buffered one.
func TestUncodedTypesStreamedRows(t *testing.T) {
	pool := openSettingsPool(t, dsnFromEnv(t))
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const q = "SELECT g::int4, ('10.0.' || (g/256)::text || '.' || (g%256)::text)::inet, ('1 day ' || g::text || ' seconds')::interval " +
		"FROM generate_series(1, $1::int) g"
	wantIP := func(i int64) string {
		return "10.0." + strconv.FormatInt(i/256, 10) + "." + strconv.FormatInt(i%256, 10)
	}
	for _, n := range []int{50, 2000, 5000} {
		t.Run(strconv.Itoa(n)+"/native", func(t *testing.T) {
			rows, err := pool.QueryContext(ctx, q, n)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got := 0
			for rows.Next() {
				var i int64
				var ip, iv string
				if err := rows.Scan(&i, &ip, &iv); err != nil {
					t.Fatalf("row %d: %v", got, err)
				}
				if want := wantIP(i); ip != want {
					t.Fatalf("row %d: inet %q, want %q", got, ip, want)
				}
				if !strings.HasPrefix(iv, "1 day ") {
					t.Fatalf("row %d: interval %q, want its text", got, iv)
				}
				got++
			}
			if err := rows.Err(); err != nil || got != n {
				t.Fatalf("%d rows, err %v, want %d", got, err, n)
			}
		})
		t.Run(strconv.Itoa(n)+"/database-sql", func(t *testing.T) {
			rows, err := db.QueryContext(ctx, q, n)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			got := 0
			for rows.Next() {
				var i int64
				var ip, iv string
				if err := rows.Scan(&i, &ip, &iv); err != nil {
					t.Fatalf("row %d: %v", got, err)
				}
				if want := wantIP(i); ip != want {
					t.Fatalf("row %d: inet %q, want %q", got, ip, want)
				}
				if !strings.HasPrefix(iv, "1 day ") {
					t.Fatalf("row %d: interval %q, want its text", got, iv)
				}
				got++
			}
			if err := rows.Err(); err != nil || got != n {
				t.Fatalf("%d rows, err %v, want %d", got, err, n)
			}
		})
	}
}
