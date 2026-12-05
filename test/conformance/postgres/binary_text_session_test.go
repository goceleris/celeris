//go:build postgres

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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

// Interval infinity. PostgreSQL 17 and later have infinity and -infinity, whose
// binary form is the maximum (minimum) in all three fields: the driver decodes
// them to the server's text. Before 17 the literal is a syntax error. The same
// bit pattern with a finite meaning, months, days and microseconds all at their
// largest value, is a valid interval on PostgreSQL 15 and 16, which print it as a
// finite interval; the binary form cannot tell the two apart, so the driver prints
// infinity (named in doc_limits.go). Every server version asserts what it does.
func TestBinaryTextCodecsIntervalInfinity(t *testing.T) {
	pool := openSettingsPool(t, dsnFromEnv(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var ver string
	if err := pool.QueryRow(ctx, "SHOW server_version_num").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	num, _ := strconv.Atoi(ver)
	read := func(lit string) (simple, got string, simpleErr error) {
		simpleErr = pool.QueryRow(ctx, "SELECT '"+lit+"'::interval").Scan(&simple)
		if simpleErr != nil {
			return
		}
		if err := pool.QueryRow(ctx, "SELECT '"+lit+"'::interval WHERE $1::int = 1", 1).Scan(&got); err != nil {
			t.Errorf("interval %q, extended protocol: %v", lit, err)
		}
		return
	}
	for _, lit := range []string{"infinity", "-infinity"} {
		simple, got, err := read(lit)
		switch {
		case num < 170000:
			var pe *postgres.PGError
			if !errors.As(err, &pe) {
				t.Errorf("PostgreSQL %d, interval %q: got %q err %v, want a server error (no interval infinity before 17)", num, lit, simple, err)
			}
		case err != nil || got != simple || got != lit:
			t.Errorf("interval %q: extended %q, simple %q err %v, want %q on both", lit, got, simple, err, lit)
		}
	}
	const max = "2147483647 months 2147483647 days 2562047788:00:54.775807"
	simple, got, err := read(max)
	switch {
	case err != nil:
		var pe *postgres.PGError
		if !errors.As(err, &pe) {
			t.Errorf("interval %q: %v, want a value or a server error", max, err)
		}
	case num >= 150000 && num < 170000:
		const finite = "178956970 years 7 mons 2147483647 days 2562047788:00:54.775807"
		if simple != finite || got != "infinity" {
			t.Errorf("PostgreSQL %d: simple %q, extended %q, want %q and the documented %q", num, simple, got, finite, "infinity")
		}
	case got != simple:
		t.Errorf("PostgreSQL %d, interval %q: extended %q, simple %q", num, max, got, simple)
	}
}

// INSERT ... RETURNING through Query takes the unnamed path (it is not a cached
// statement), and the eight types read the same there as on the cached path.
func TestBinaryTextCodecsReturning(t *testing.T) {
	cached := openSettingsPool(t, dsnFromEnv(t))
	unnamed := openSettingsPool(t, withParams(dsnFromEnv(t), "auto_cache_statements=false"))
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	table := uniqueTableName(t, "retdec")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (i inet, c cidr, m macaddr, m8 macaddr8, t time, tz timetz, iv interval, o oid)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	const ins = "INSERT INTO %s VALUES ($1::inet, $2::cidr, $3::macaddr, $4::macaddr8, $5::time, $6::timetz, $7::interval, $8::oid) " +
		"RETURNING i, c, m, m8, t, tz, iv, o"
	want := []string{"192.168.1.5/24", "10.0.0.0/8", "08:00:2b:01:02:03", "08:00:2b:01:02:03:04:05", "12:34:56.789", "12:34:56.789+05:30", "1 day 02:03:04", "4294967295"}
	args := make([]any, len(want))
	for i, w := range want {
		args[i] = w
	}
	q := fmt.Sprintf(ins, table)
	for name, pool := range map[string]*postgres.Pool{"cached": cached, "unnamed": unnamed} {
		var got [8]string
		if err := pool.QueryRow(ctx, q, args...).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6], &got[7]); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: column %d is %q, want %q", name, i, got[i], want[i])
			}
		}
	}
	var got [8]string
	if err := db.QueryRowContext(ctx, q, args...).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6], &got[7]); err != nil {
		t.Fatalf("database/sql: %v", err)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("database/sql: column %d is %q, want %q", i, got[i], want[i])
		}
	}
}

// An IPv6 address with a zone is not an inet value: the server rejects it, so
// the driver never has one to decode.
func TestInetWithZoneIsRejectedByTheServer(t *testing.T) {
	pool := openSettingsPool(t, dsnFromEnv(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var s string
	err := pool.QueryRow(ctx, "SELECT 'fe80::1%eth0'::inet WHERE $1::int = 1", 1).Scan(&s)
	var pe *postgres.PGError
	if !errors.As(err, &pe) {
		t.Errorf("inet with a zone: got %q err %v, want a server error", s, err)
	}
}
