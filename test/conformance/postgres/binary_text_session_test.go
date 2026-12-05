//go:build postgres

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/postgres"
)

// The text the binary result of time, timetz, interval, inet, cidr, macaddr,
// macaddr8 and oid decodes to equals the server's own text under the session
// settings that change a text-format result (DateStyle, TimeZone,
// IntervalStyle, and the "weird" role of the differential probe), with one named
// exception: an interval is always in the postgres IntervalStyle form, because
// the binary form carries no style (the simple protocol follows the session's
// style). The cached and the unnamed path are read, and the simple protocol is
// the oracle.
func TestBinaryTextCodecsUnderSessionSettings(t *testing.T) {
	type val struct{ typ, lit, text string }
	vals := []val{
		{"time", "'00:00:00'", "00:00:00"},
		{"time", "'24:00:00'", "24:00:00"},
		{"time", "'23:59:59.999999'", "23:59:59.999999"},
		{"time", "'12:34:56.5'", "12:34:56.5"},
		{"timetz", "'12:34:56.789+05:30'", "12:34:56.789+05:30"},
		{"timetz", "'24:00:00-15:59:59'", "24:00:00-15:59:59"},
		{"timetz", "'00:00:00+00:00:01'", "00:00:00+00:00:01"},
		{"timetz", "'01:02:03+00'", "01:02:03+00"},
		{"interval", "'1 year 2 mons -3 days 04:05:06.789'", "1 year 2 mons -3 days +04:05:06.789"},
		{"interval", "'-1 day'", "-1 days"},
		{"interval", "'00:00:00'", "00:00:00"},
		{"inet", "'192.168.1.5/24'", "192.168.1.5/24"},
		{"inet", "'10.0.0.1/32'", "10.0.0.1"},
		{"inet", "'::1'", "::1"},
		{"inet", "'2001:db8::/32'", "2001:db8::/32"},
		{"inet", "'::ffff:1.2.3.4/128'", "::ffff:1.2.3.4"},
		{"inet", "'fe80::1:0:0:1/64'", "fe80::1:0:0:1/64"},
		{"cidr", "'10.0.0.0/8'", "10.0.0.0/8"},
		{"cidr", "'2001:db8::/32'", "2001:db8::/32"},
		{"cidr", "'::/0'", "::/0"},
		{"macaddr", "'08:00:2b:01:02:03'", "08:00:2b:01:02:03"},
		{"macaddr8", "'08:00:2b:01:02:03:04:05'", "08:00:2b:01:02:03:04:05"},
		{"oid", "4294967295", "4294967295"},
		{"oid", "0", "0"},
	}
	for _, c := range []struct {
		name     string
		settings []string
	}{
		{"datestyle-sql-dmy", []string{"DateStyle = 'SQL, DMY'"}},
		{"datestyle-german", []string{"DateStyle = 'German, DMY'"}},
		{"timezone-kolkata", []string{"TimeZone = 'Asia/Kolkata'"}},
		{"timezone-new-york", []string{"TimeZone = 'America/New_York'"}},
		{"intervalstyle-sql-standard", []string{"IntervalStyle = 'sql_standard'"}},
		{"intervalstyle-iso-8601", []string{"IntervalStyle = 'iso_8601'"}},
		{"intervalstyle-postgres-verbose", []string{"IntervalStyle = 'postgres_verbose'"}},
		{"weird-role", []string{"extra_float_digits = 0", "DateStyle = 'SQL, DMY'", "bytea_output = 'escape'"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := settingsRole(t, c.settings...)
			pools := map[string]*postgres.Pool{
				"cached":  openSettingsPool(t, base),
				"unnamed": openSettingsPool(t, withParams(base, "auto_cache_statements=false")),
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var style string
			if err := pools["cached"].QueryRow(ctx, "SHOW IntervalStyle").Scan(&style); err != nil {
				t.Fatal(err)
			}
			for _, v := range vals {
				q := "SELECT " + v.lit + "::" + v.typ
				var simple string
				if err := pools["cached"].QueryRow(ctx, q).Scan(&simple); err != nil {
					t.Fatalf("%s %s, simple protocol: %v", v.typ, v.lit, err)
				}
				if v.typ != "interval" && simple != v.text {
					t.Errorf("%s %s: the simple protocol's text is %q under %s, test table says %q", v.typ, v.lit, simple, c.name, v.text)
				}
				for path, pool := range pools {
					var got string
					if err := pool.QueryRow(ctx, q+" WHERE $1::int = 1", 1).Scan(&got); err != nil {
						t.Errorf("%s %s, %s: %v", v.typ, v.lit, path, err)
						continue
					}
					if got != v.text {
						t.Errorf("%s %s, %s: got %q, want %q (the server prints %q under %s)", v.typ, v.lit, path, got, v.text, simple, c.name)
					}
					if v.typ == "interval" && style == "postgres" && got != simple {
						t.Errorf("%s %s, %s: got %q, the server prints %q", v.typ, v.lit, path, got, simple)
					}
				}
			}
		})
	}
}

// infinity and -infinity as an interval (PostgreSQL 17 and later) decode to the
// server's text; before 17 the server rejects the literal and the test skips.
func TestBinaryTextCodecsIntervalInfinity(t *testing.T) {
	pool := openSettingsPool(t, dsnFromEnv(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, lit := range []string{"infinity", "-infinity"} {
		var simple string
		if err := pool.QueryRow(ctx, "SELECT '"+lit+"'::interval").Scan(&simple); err != nil {
			t.Skipf("this server has no interval infinity: %v", err)
		}
		var got string
		if err := pool.QueryRow(ctx, "SELECT '"+lit+"'::interval WHERE $1::int = 1", 1).Scan(&got); err != nil || got != simple {
			t.Errorf("interval %s: got %q err %v, want the server's text %q", lit, got, err, simple)
		}
	}
}
