//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"net"
	"strings"
	"testing"
	"time"
)

// recordingScanner is a custom sql.Scanner that keeps what it was handed.
type recordingScanner struct{ got any }

func (r *recordingScanner) Scan(v any) error { r.got = v; return nil }

// The eight binary-to-text types give the same decoded value, Go type
// included, with arguments (binary result, decoded by the binary decoder) and
// without (simple protocol, decoded by the text decoder): a string, an int64
// for oid. That holds for an *any and a custom sql.Scanner of the native Pool
// and for database/sql's any and Scanner, on the cached and the unnamed path.
// A *[]byte keeps the bytes as the server sent them: the text without
// arguments.
func TestBinaryTextCodecsSameValueWithAndWithoutArguments(t *testing.T) {
	vals := []struct {
		typ, lit string
		want     any
	}{
		{"time", "'12:34:56.789'", "12:34:56.789"},
		{"timetz", "'12:34:56.789+05:30'", "12:34:56.789+05:30"},
		{"interval", "'1 year 2 mons -3 days 04:05:06.789'", "1 year 2 mons -3 days +04:05:06.789"},
		{"interval", "'-1 day'", "-1 days"},
		{"inet", "'192.168.1.5/24'", "192.168.1.5/24"},
		{"inet", "'::1'", "::1"},
		{"cidr", "'10.0.0.0/8'", "10.0.0.0/8"},
		{"macaddr", "'08:00:2b:01:02:03'", "08:00:2b:01:02:03"},
		{"macaddr8", "'08:00:2b:01:02:03:04:05'", "08:00:2b:01:02:03:04:05"},
		{"oid", "4294967295", int64(4294967295)},
		{"oid", "0", int64(0)},
	}
	dsn := dsnFromEnv(t)
	cached := openSettingsPool(t, dsn)
	unnamed := openSettingsPool(t, withParams(dsn, "auto_cache_statements=false"))
	db := openDB(t)
	dbNC, err := sql.Open(driverName, withParams(dsn, "auto_cache_statements=false"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbNC.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, v := range vals {
		simpleQ := "SELECT " + v.lit + "::" + v.typ
		extQ := simpleQ + " WHERE $1::int = 1"
		type read struct {
			name string
			scan func(dest any) error
		}
		reads := []read{
			{"pool simple", func(d any) error { return cached.QueryRow(ctx, simpleQ).Scan(d) }},
			{"pool cached", func(d any) error { return cached.QueryRow(ctx, extQ, 1).Scan(d) }},
			{"pool unnamed", func(d any) error { return unnamed.QueryRow(ctx, extQ, 1).Scan(d) }},
			{"database/sql simple", func(d any) error { return db.QueryRowContext(ctx, simpleQ).Scan(d) }},
			{"database/sql cached", func(d any) error { return db.QueryRowContext(ctx, extQ, 1).Scan(d) }},
			{"database/sql unnamed", func(d any) error { return dbNC.QueryRowContext(ctx, extQ, 1).Scan(d) }},
		}
		for _, r := range reads {
			var a any
			if err := r.scan(&a); err != nil || a != v.want {
				t.Errorf("%s %s, %s, *any: %T(%v) err %v, want %T(%v)", v.typ, v.lit, r.name, a, a, err, v.want, v.want)
			}
			var sc recordingScanner
			if err := r.scan(&sc); err != nil || sc.got != v.want {
				t.Errorf("%s %s, %s, custom Scanner: %T(%v) err %v, want %T(%v)", v.typ, v.lit, r.name, sc.got, sc.got, err, v.want, v.want)
			}
		}
		// Without arguments a *[]byte is the text the server sent (native and database/sql).
		var text string
		if err := cached.QueryRow(ctx, "SELECT ("+v.lit+"::"+v.typ+")::text").Scan(&text); err != nil {
			t.Fatal(err)
		}
		if v.typ == "inet" {
			text = strings.TrimSuffix(text, "/128") // text(inet) keeps /128 and /32, the output function does not
			text = strings.TrimSuffix(text, "/32")
		}
		var b []byte
		if err := cached.QueryRow(ctx, simpleQ).Scan(&b); err != nil || string(b) != text {
			t.Errorf("%s %s, pool simple, *[]byte: %q err %v, want the text %q", v.typ, v.lit, b, err, text)
		}
		var sb []byte
		if err := db.QueryRowContext(ctx, simpleQ).Scan(&sb); err != nil || string(sb) != text {
			t.Errorf("%s %s, database/sql simple, *[]byte: %q err %v, want the text %q", v.typ, v.lit, sb, err, text)
		}
	}

	// database/sql has one value for macaddr on both paths, a string, so a
	// *net.HardwareAddr is database/sql's own error without arguments too.
	for _, q := range []struct {
		name string
		q    string
		args []any
	}{
		{"simple", "SELECT '08:00:2b:01:02:03'::macaddr", nil},
		{"cached", "SELECT '08:00:2b:01:02:03'::macaddr WHERE $1::int = 1", []any{1}},
	} {
		var hw net.HardwareAddr
		err := db.QueryRowContext(ctx, q.q, q.args...).Scan(&hw)
		if err == nil || !strings.Contains(err.Error(), "storing driver.Value type string into type *net.HardwareAddr") {
			t.Errorf("macaddr into *net.HardwareAddr, database/sql %s: %v err %v, want database/sql's string error", q.name, hw, err)
		}
	}
}

// The IntervalStyle rule of the driver's doc, both halves: an interval read
// with query arguments is in the postgres style whatever the session's
// IntervalStyle; read without arguments it is the server's own text, which
// follows IntervalStyle. Pinned under iso_8601 and sql_standard (and
// postgres_verbose), with postgres, the default, where the two are the same
// string. With arguments: the native Pool's cached and unnamed paths and
// database/sql's cached and unnamed paths. Without: the native Pool and
// database/sql, each equal to the server's own ::text under that style and to
// the literal the test states. A decoder that follows the session's style with
// arguments too is issue #1622.
func TestBinaryTextCodecsIntervalStyleOnBothPaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const lit = "'1 year 2 mons -3 days 04:05:06.789'::interval"
	const pg = "1 year 2 mons -3 days +04:05:06.789"
	for _, c := range []struct {
		style   string
		without string
	}{
		{"postgres", pg},
		{"iso_8601", "P1Y2M-3DT4H5M6.789S"},
		{"sql_standard", "+1-2 -3 +4:05:06.789"},
		{"postgres_verbose", "@ 1 year 2 mons -3 days 4 hours 5 mins 6.789 secs"},
	} {
		t.Run(c.style, func(t *testing.T) {
			dsn := settingsRole(t, "IntervalStyle = '"+c.style+"'")
			cached := openSettingsPool(t, dsn)
			unnamed := openSettingsPool(t, withParams(dsn, "auto_cache_statements=false"))
			db, err := sql.Open(driverName, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			dbNC, err := sql.Open(driverName, withParams(dsn, "auto_cache_statements=false"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dbNC.Close() })
			var style, server string
			if err := cached.QueryRow(ctx, "SHOW IntervalStyle").Scan(&style); err != nil || style != c.style {
				t.Fatalf("SHOW IntervalStyle: %q err %v, want %q", style, err, c.style)
			}
			if err := cached.QueryRow(ctx, "SELECT ("+lit+")::text").Scan(&server); err != nil {
				t.Fatal(err)
			}
			if server != c.without {
				t.Fatalf("the server prints %q under %s, the test states %q", server, c.style, c.without)
			}
			withArgs := "SELECT " + lit + " WHERE $1::int = 1"
			// With query arguments: the postgres style.
			for name, scan := range map[string]func(*any) error{
				"pool cached":          func(a *any) error { return cached.QueryRow(ctx, withArgs, 1).Scan(a) },
				"pool unnamed":         func(a *any) error { return unnamed.QueryRow(ctx, withArgs, 1).Scan(a) },
				"database/sql cached":  func(a *any) error { return db.QueryRowContext(ctx, withArgs, 1).Scan(a) },
				"database/sql unnamed": func(a *any) error { return dbNC.QueryRowContext(ctx, withArgs, 1).Scan(a) },
			} {
				var a any
				if err := scan(&a); err != nil || a != pg {
					t.Errorf("IntervalStyle %s, with arguments, %s: %T(%v) err %v, want the postgres style %q", c.style, name, a, a, err, pg)
				}
			}
			// Without arguments: the server's own text, which follows IntervalStyle.
			for name, scan := range map[string]func(*any) error{
				"pool":         func(a *any) error { return cached.QueryRow(ctx, "SELECT "+lit).Scan(a) },
				"database/sql": func(a *any) error { return db.QueryRowContext(ctx, "SELECT "+lit).Scan(a) },
			} {
				var a any
				if err := scan(&a); err != nil || a != server {
					t.Errorf("IntervalStyle %s, without arguments, %s: %T(%v) err %v, want the server's own text %q", c.style, name, a, a, err, server)
				}
			}
		})
	}
}
