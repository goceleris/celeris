//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// A prepared statement's result formats follow the description its server-side
// statement has. The column of the table is an int4 when the statement is
// prepared and an inet after ALTER TABLE ... TYPE; DEALLOCATE ALL then drops the
// server's copy, the driver prepares the statement again, and the new
// description (inet, no binary decoder) is asked for in text, on that call and
// on the next.
//
// Without the DEALLOCATE the server answers every later call of the old
// statement with SQLSTATE 0A000 (cached plan must not change result type), as it
// did before the result formats were chosen per column.
func TestResultFormatsFollowTheReprepare(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	table := uniqueTableName(t, "reprep")
	for _, q := range []string{
		"CREATE TABLE " + table + " (id int primary key, c int4)",
		"INSERT INTO " + table + " VALUES (1, 7)",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

	var st *sql.Stmt
	if st, err = conn.PrepareContext(ctx, "SELECT c FROM "+table+" WHERE id = $1"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var n int64
	if err := st.QueryRowContext(ctx, 1).Scan(&n); err != nil || n != 7 {
		t.Fatalf("before the change: %d err %v, want 7", n, err)
	}

	for _, q := range []string{
		"ALTER TABLE " + table + " ALTER COLUMN c TYPE inet USING '10.0.0.1'::inet",
		"DEALLOCATE ALL",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := range 2 {
		var s string
		var b []byte
		if err := st.QueryRowContext(ctx, 1).Scan(&s); err != nil || s != "10.0.0.1" {
			t.Fatalf("call %d after the change: *string %q err %v, want the text of the inet", i+1, s, err)
		}
		if err := st.QueryRowContext(ctx, 1).Scan(&b); err != nil || string(b) != "10.0.0.1" {
			t.Fatalf("call %d after the change: *[]byte %q err %v, want the text of the inet", i+1, b, err)
		}
	}
}

// A cached query (the default path) whose column changes from int4 to inet gets
// the server's SQLSTATE 0A000 (cached plan must not change result type) on the
// first call after the change, as before. The driver then drops the statement,
// so the next call prepares it again and reads the inet in text. On main every
// later call returned the same error. A call inside a transaction is not
// retried: the error aborts the transaction, and the call after the rollback
// works.
func TestResultFormatsAfterSchemaChangeOnTheCachedPath(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	table := uniqueTableName(t, "schema")
	for _, q := range []string{
		"CREATE TABLE " + table + " (id int primary key, c int4)",
		"INSERT INTO " + table + " VALUES (1, 7)",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	q := "SELECT c FROM " + table + " WHERE id = $1"
	var n int64
	for range 2 {
		if err := conn.QueryRowContext(ctx, q, 1).Scan(&n); err != nil || n != 7 {
			t.Fatalf("before the change: %d err %v, want 7", n, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE "+table+" ALTER COLUMN c TYPE inet USING '10.0.0.1'::inet"); err != nil {
		t.Fatal(err)
	}
	var s string
	err = conn.QueryRowContext(ctx, q, 1).Scan(&s)
	if err == nil || !strings.Contains(err.Error(), "0A000") {
		t.Fatalf("first call after the change: %q err %v, want SQLSTATE 0A000", s, err)
	}
	for i := range 2 {
		if err := conn.QueryRowContext(ctx, q, 1).Scan(&s); err != nil || s != "10.0.0.1" {
			t.Fatalf("call %d after the error: %q err %v, want the text of the inet", i+2, s, err)
		}
	}

	// The same inside a transaction: a second change, the error aborts the
	// transaction, the statement is dropped, and the call after the rollback works
	// (the column is text now, which has a codec).
	if _, err := conn.ExecContext(ctx, "ALTER TABLE "+table+" ALTER COLUMN c TYPE text USING c::text"); err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, q, 1).Scan(&s); err == nil || !strings.Contains(err.Error(), "0A000") {
		t.Fatalf("in a transaction: %q err %v, want SQLSTATE 0A000", s, err)
	}
	_ = tx.Rollback()
	if err := conn.QueryRowContext(ctx, q, 1).Scan(&s); err != nil || s != "10.0.0.1/32" {
		t.Fatalf("after the rollback: %q err %v, want 10.0.0.1/32 (the column is text now)", s, err)
	}
}
