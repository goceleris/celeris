//go:build linux && postgres

package postgres

import (
	"bytes"
	"context"
	"database/sql/driver"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/internal/eventloop"
)

// TestStreamedDecodedTypesAgainstServer runs the eight binary-to-text decoders on
// the streamed-row path of the real event loop against a real server
// (CELERIS_PG_DSN; build tags linux and postgres, so the Drivers workflow runs it):
// 3000 rows of three alternating literals per type, forced onto the asynchronous
// path so the rows are promoted to a streamRows after the 64th. The test fails if
// the result did not stream (it would prove nothing), and compares the decoded
// *string and the kind of *any with the server's own text of the same value. For
// interval the third literal is the all-maximum pattern on PostgreSQL 15 and 16
// (a finite interval there: the streamed codec resolution must pick the pre-17
// decoder), infinity on 17 and later.
func TestStreamedDecodedTypesAgainstServer(t *testing.T) {
	raw := os.Getenv("CELERIS_PG_DSN")
	if raw == "" {
		t.Skip("skipping: CELERIS_PG_DSN not set")
	}
	dsn, err := ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	prov, err := eventloop.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eventloop.Release(prov)

	ctx0, cancel0 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel0()
	probe, err := dialConn(ctx0, prov, nil, dsn, 0)
	if err != nil {
		t.Fatal(err)
	}
	inner0, err := probe.QueryContext(ctx0, "SELECT current_setting('server_version_num')::int, current_setting('server_version')", nil)
	if err != nil {
		t.Fatal(err)
	}
	vrows := acquireRows(inner0, nil, nil)
	var num int
	var version string
	if !vrows.Next() || vrows.Scan(&num, &version) != nil {
		t.Fatal("server_version")
	}
	_ = vrows.Close()
	num /= 10000
	// The conn learned the version from ParameterStatus at startup.
	if got := probe.pre17.Load(); got != (num < 17) {
		t.Fatalf("server %s: pre17 = %v", version, got)
	}
	_ = probe.Close()
	third := "'0'"
	switch {
	case num >= 17:
		third = "'infinity'"
	case num >= 15:
		third = "'2147483647 months 2147483647 days 2562047788:00:54.775807'"
	}

	for _, c := range []struct {
		typ    string
		lits   [3]string
		oracle string // the server's text of v
		isInt  bool
	}{
		{"time", [3]string{"'00:00:00'", "'24:00:00'", "'23:59:59.999999'"}, "v::text", false},
		{"timetz", [3]string{"'12:34:56.789+05:30'", "'24:00:00-15:59:59'", "'00:00:00+00:00:01'"}, "v::text", false},
		{"interval", [3]string{"'1 year 2 mons -3 days 04:05:06.789'", "'-1 day'", third}, "v::text", false},
		{"inet", [3]string{"'192.168.1.5/24'", "'10.0.0.1/32'", "'::ffff:1.2.3.4/128'"}, "concat(v)", false},
		{"cidr", [3]string{"'10.0.0.0/8'", "'2001:db8::/32'", "'::/0'"}, "v::text", false},
		{"macaddr", [3]string{"'08:00:2b:01:02:03'", "'00:00:00:00:00:00'", "'ff:ff:ff:ff:ff:ff'"}, "v::text", false},
		{"macaddr8", [3]string{"'08:00:2b:01:02:03:04:05'", "'00:00:00:00:00:00:00:00'", "'ff:ff:ff:ff:ff:ff:ff:ff'"}, "v::text", false},
		{"oid", [3]string{"0", "4294967295", "26"}, "v::text", true},
	} {
		q := `SELECT v, ` + c.oracle + `, repeat('x', 300) FROM (SELECT CASE i % 3 WHEN 0 THEN ` + c.lits[0] + `::` + c.typ +
			` WHEN 1 THEN ` + c.lits[1] + `::` + c.typ + ` ELSE ` + c.lits[2] + `::` + c.typ + ` END AS v FROM generate_series(1, 3000) AS i) s`
		for _, mode := range []string{"simple", "extended"} {
			t.Run(c.typ+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				conn, err := dialConn(ctx, prov, nil, dsn, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				conn.syncLoop = nil // the asynchronous path, which streams
				query, args := q, []driver.NamedValue(nil)
				if mode == "extended" {
					query = q + " WHERE $1::int = 1"
					args = []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
				}
				inner, err := conn.QueryContext(ctx, query, args)
				if err != nil {
					t.Fatal(err)
				}
				if _, streamed := inner.(*streamRows); !streamed {
					t.Fatalf("the asynchronous path did not stream (%T): the test would prove nothing", inner)
				}
				rows := acquireRows(inner, nil, nil)
				defer func() { _ = rows.Close() }()
				n := 0
				var got, want, pad string
				var anyv any
				for rows.Next() {
					n++
					if err := rows.Scan(&got, &want, &pad); err != nil {
						t.Fatalf("row %d *string: %v", n, err)
					}
					if got != want {
						t.Fatalf("row %d: decoded %q, the server prints %q (server_version %s, %s)", n, got, want, version, mode)
					}
					if err := rows.Scan(&anyv, &want, &pad); err != nil {
						t.Fatalf("row %d *any: %v", n, err)
					}
					switch v := anyv.(type) {
					case string:
						if c.isInt || mode == "extended" && v != want {
							t.Fatalf("row %d: *any %T %q, want the text %q (extended) as a string", n, anyv, v, want)
						}
					case int64:
						if !c.isInt || strconv.FormatInt(v, 10) != want {
							t.Fatalf("row %d: *any int64 %d, want %s", n, v, want)
						}
					case []byte:
						if mode != "simple" || string(v) != want {
							t.Fatalf("row %d: *any []byte %q in %s mode", n, v, mode)
						}
					default:
						t.Fatalf("row %d: *any %T", n, anyv)
					}
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				if n != 3000 {
					t.Fatalf("got %d rows", n)
				}
				t.Logf("%s %s: 3000 rows streamed, server_version %s", c.typ, mode, version)
			})
		}
	}
}

// Decision 1: a native *[]byte of the eight decoded types holds the wire bytes on
// every path of the extended protocol, the streamed path included (there the row
// holds the decoded value, so Rows.Scan hands a *[]byte the raw cell). The same
// query gives the same bytes buffered and streamed. Only the eight: a coded type
// outside them keeps what the streamed path has always given it.
func TestStreamedNativeBytesAreWireBytesOfTheEight(t *testing.T) {
	raw := os.Getenv("CELERIS_PG_DSN")
	if raw == "" {
		t.Skip("skipping: CELERIS_PG_DSN not set")
	}
	dsn, err := ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	prov, err := eventloop.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eventloop.Release(prov)
	for _, c := range []struct {
		expr string
		wire []byte
	}{
		{"'12:34:56.789'::time", []byte{0, 0, 0, 10, 0x8b, 0xe6, 0x26, 0x08}},
		{"'12:34:56.789+05:30'::timetz", []byte{0, 0, 0, 10, 0x8b, 0xe6, 0x26, 0x08, 0xff, 0xff, 0xb2, 0xa8}},
		{"'1 day 02:03:04'::interval", intervalWire(7384000000, 1, 0)},
		{"'10.0.0.1'::inet", []byte{2, 32, 0, 4, 10, 0, 0, 1}},
		{"'10.0.0.0/8'::cidr", []byte{2, 8, 1, 4, 10, 0, 0, 0}},
		{"'08:00:2b:01:02:03'::macaddr", []byte{8, 0, 0x2b, 1, 2, 3}},
		{"'08:00:2b:01:02:03:04:05'::macaddr8", []byte{8, 0, 0x2b, 1, 2, 3, 4, 5}},
		{"4294967295::oid", []byte{0xff, 0xff, 0xff, 0xff}},
	} {
		for _, asyncOnly := range []bool{false, true} {
			name := c.expr
			if asyncOnly {
				name += " streamed"
			} else {
				name += " buffered"
			}
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				conn, err := dialConn(ctx, prov, nil, dsn, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				n := 3000
				if asyncOnly {
					conn.syncLoop = nil // the asynchronous path, which streams past 64 rows
				} else {
					n = 3
				}
				inner, err := conn.QueryContext(ctx, "SELECT "+c.expr+", repeat('x', 300) FROM generate_series(1, "+strconv.Itoa(n)+") WHERE $1::int = 1",
					[]driver.NamedValue{{Ordinal: 1, Value: int64(1)}})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := inner.(*streamRows); ok != asyncOnly {
					t.Fatalf("streamed = %v, want %v", ok, asyncOnly)
				}
				rows := acquireRows(inner, nil, nil)
				defer func() { _ = rows.Close() }()
				var pad string
				got := 0
				for rows.Next() {
					var b []byte
					if err := rows.Scan(&b, &pad); err != nil {
						t.Fatalf("row %d: *[]byte: %v", got+1, err)
					}
					if !bytes.Equal(b, c.wire) {
						t.Fatalf("row %d: *[]byte = %q, want the wire bytes %q", got+1, b, c.wire)
					}
					got++
				}
				if err := rows.Err(); err != nil || got != n {
					t.Fatalf("%d rows, err %v, want %d", got, err, n)
				}
			})
		}
	}
}
