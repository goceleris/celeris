//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/postgres"
)

// rfTable creates a table (id int, c int4) with one row (1, 7) and returns its
// name and the cached query that reads c.
func rfTable(ctx context.Context, t *testing.T, db *sql.DB, label string) (table, query string) {
	t.Helper()
	table = uniqueTableName(t, label)
	for _, q := range []string{
		"CREATE TABLE " + table + " (id int primary key, c int4)",
		"INSERT INTO " + table + " VALUES (1, 7)",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	return table, "SELECT c FROM " + table + " WHERE id = $1"
}

func rfIs0A000(err error) bool { return err != nil && strings.Contains(err.Error(), "0A000") }

// The native Pool (not database/sql) on one connection: the cached query gets
// the 0A000 once after ALTER TABLE ... TYPE, then reads the text, and the
// connection ends with one server statement for the query.
func TestResultFormatsSchemaChangeOnTheNativePool(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	table, q := rfTable(ctx, t, db, "nativepool")
	p, err := openPoolEngine(dsnFromEnv(t), postgres.WithMaxOpen(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	var s string
	for range 3 {
		if err := p.QueryRow(ctx, q, 1).Scan(&s); err != nil || s != "7" {
			t.Fatalf("before the change: %q err %v, want 7", s, err)
		}
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+table+" ALTER COLUMN c TYPE inet USING '10.0.0.1'::inet"); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, q, 1).Scan(&s); !rfIs0A000(err) {
		t.Fatalf("first call after the change: %q err %v, want SQLSTATE 0A000", s, err)
	}
	for i := range 5 {
		if err := p.QueryRow(ctx, q, 1).Scan(&s); err != nil || s != "10.0.0.1" {
			t.Fatalf("call %d after the error: %q err %v, want the text of the inet", i+2, s, err)
		}
	}
	var n int
	if err := p.QueryRow(ctx, "SELECT count(*)::int FROM pg_prepared_statements WHERE statement LIKE $1", "SELECT c FROM "+table+" %").Scan(&n); err != nil || n != 1 {
		t.Errorf("server statements for the query: %d err %v, want 1", n, err)
	}
}

// A user function that raises SQLSTATE 0A000 at run time (not a changed result
// type) drops the cached statement too, and the next call prepares it again. The
// errors reach the calls that caused them, nothing leaks, and inside a
// transaction the error aborts it as any error does.
func TestResultFormatsRuntime0A000(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fn := uniqueTableName(t, "raise")
	if _, err := db.ExecContext(ctx, "CREATE FUNCTION "+fn+"(a int) RETURNS inet LANGUAGE plpgsql AS $$ BEGIN IF a = 0 THEN RAISE EXCEPTION 'unsupported' USING ERRCODE = '0A000'; END IF; RETURN '10.0.0.'||a; END $$"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP FUNCTION IF EXISTS " + fn + "(int)") })
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	q := "SELECT " + fn + "($1)"
	var s string
	for i := range 60 {
		a := i % 3 // 0 raises
		err := conn.QueryRowContext(ctx, q, a).Scan(&s)
		switch {
		case a == 0 && !rfIs0A000(err):
			t.Fatalf("call %d (a=0): %q err %v, want 0A000", i, s, err)
		case a != 0 && (err != nil || s != fmt.Sprintf("10.0.0.%d", a)):
			t.Fatalf("call %d (a=%d): %q err %v", i, a, s, err)
		}
	}
	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*)::int FROM pg_prepared_statements WHERE statement = $1", q).Scan(&n); err != nil || n > 1 {
		t.Errorf("server statements for the query: %d err %v, want at most 1", n, err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, q, 1).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, q, 0).Scan(&s); !rfIs0A000(err) {
		t.Fatalf("in a transaction, a=0: %v, want 0A000", err)
	}
	if err := tx.QueryRowContext(ctx, q, 1).Scan(&s); err == nil || !strings.Contains(err.Error(), "25P02") {
		t.Errorf("in the aborted transaction: %v, want 25P02", err)
	}
	_ = tx.Rollback()
	if err := conn.QueryRowContext(ctx, q, 2).Scan(&s); err != nil || s != "10.0.0.2" {
		t.Fatalf("after the rollback: %q err %v", s, err)
	}
}

// A statement from Prepare keeps the server's copy and the error after ALTER TABLE
// ... TYPE, unless the same query runs through the cached path on the same
// connection: Prepare reuses the cached statement, so the cached path's 0A000
// drops the one server statement both use, and the handle recovers on its next
// call (26000, prepared again, the new description). Nothing leaks.
func TestResultFormatsPrepareSharesTheCachedStatement(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	table, q := rfTable(ctx, t, db, "shared")
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	var s string
	if err := conn.QueryRowContext(ctx, q, 1).Scan(&s); err != nil || s != "7" {
		t.Fatalf("cached before: %q err %v", s, err)
	}
	st, err := conn.PrepareContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.QueryRowContext(ctx, 1).Scan(&s); err != nil || s != "7" {
		t.Fatalf("handle before: %q err %v", s, err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+table+" ALTER COLUMN c TYPE inet USING '10.0.0.1'::inet"); err != nil {
		t.Fatal(err)
	}
	if err := st.QueryRowContext(ctx, 1).Scan(&s); !rfIs0A000(err) {
		t.Fatalf("handle after the change: %q err %v, want 0A000 (the handle keeps the error)", s, err)
	}
	if err := conn.QueryRowContext(ctx, q, 1).Scan(&s); !rfIs0A000(err) {
		t.Fatalf("cached query after the change: %q err %v, want 0A000", s, err)
	}
	// The cached path dropped the statement the handle shares: the handle prepares it again.
	if err := st.QueryRowContext(ctx, 1).Scan(&s); err != nil || s != "10.0.0.1" {
		t.Fatalf("handle after the cached path dropped the statement: %q err %v, want the text of the inet", s, err)
	}
	if err := conn.QueryRowContext(ctx, q, 1).Scan(&s); err != nil || s != "10.0.0.1" {
		t.Fatalf("cached query again: %q err %v, want the text of the inet", s, err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*)::int FROM pg_prepared_statements WHERE statement = $1", q).Scan(&n); err != nil || n != 1 {
		t.Errorf("server statements for the query: %d err %v, want 1", n, err)
	}
}

// Types on the cached path against the simple protocol's text (a query without
// arguments is always text): the listed types and a plain domain over one of
// them are the same text through the native Pool and database/sql; an enum is its
// label; an array of a domain and an array of an enum keep the binary form, as
// every user-defined type does.
func TestResultFormatsTypeEdges(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sfx := uniqueTableName(t, "edges")
	dom, en := sfx+"_d", sfx+"_e"
	for _, q := range []string{
		"CREATE DOMAIN " + dom + " AS inet",
		"CREATE TYPE " + en + " AS ENUM ('happy','sad')",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DROP DOMAIN IF EXISTS " + dom)
		_, _ = db.Exec("DROP TYPE IF EXISTS " + en)
	})
	p, err := openPoolEngine(dsnFromEnv(t), postgres.WithMaxOpen(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	read := func(expr string) (simple sql.NullString, sqlStr sql.NullString, native []byte) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT "+expr).Scan(&simple); err != nil {
			t.Fatalf("%s, simple protocol: %v", expr, err)
		}
		q := "SELECT " + expr + " WHERE $1::int = 1"
		if err := db.QueryRowContext(ctx, q, 1).Scan(&sqlStr); err != nil {
			t.Fatalf("%s, database/sql: %v", expr, err)
		}
		if err := p.QueryRow(ctx, q, 1).Scan(&native); err != nil {
			t.Fatalf("%s, native: %v", expr, err)
		}
		return simple, sqlStr, native
	}
	for _, expr := range []string{
		"'10.1.2.3'::" + dom,
		"ARRAY['10.0.0.1'::inet,'::1'::inet]",
		"ARRAY['1 day'::interval,'-02:00'::interval]",
		"'{[1,3),[7,9)}'::int4multirange",
		"'[1,5)'::int4range",
		"'[2025-01-01,2025-02-01)'::tstzrange",
		"'12.34'::money",
		"ROW(1,'a b')",
		"'01:02:03'::time",
		"'00:00:00'::interval",
		"'{}'::inet[]",
		"NULL::inet",
		"'{1.5,NULL}'::numeric[]",
		"ARRAY[makeaclitem('pg_database_owner'::regrole,'pg_database_owner'::regrole,'SELECT',false)]",
		"'a:1 b:2'::tsvector",
		"'happy'::" + en,
	} {
		simple, viaSQL, native := read(expr)
		if viaSQL != simple || (simple.Valid && string(native) != simple.String) {
			t.Errorf("%s: simple %q, database/sql %q, native %q", expr, simple.String, viaSQL.String, native)
		}
	}
	for _, expr := range []string{
		"ARRAY['10.1.2.3'::" + dom + "]",
		"ARRAY['happy'::" + en + "]",
	} {
		simple, viaSQL, native := read(expr)
		if viaSQL == simple || string(native) == simple.String {
			t.Errorf("%s: expected the binary form on the cached path (as before), got text %q", expr, viaSQL.String)
		}
	}
}
