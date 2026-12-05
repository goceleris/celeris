//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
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

// Many callers on cached statements while ALTER TABLE ... TYPE runs. Each caller
// has its own connection and so its own cached copy of the statement: it reads
// the int4 until the change, sees SQLSTATE 0A000 at most once, and then reads the
// inet in text for good. Any other error, a value out of that order, or a second
// 0A000 fails the test. When every caller is done, each connection has exactly
// one server statement for the query: the old one was closed once (a leak would
// show as two, a missing one as zero).
func TestResultFormatsSchemaChangeWithManyCallers(t *testing.T) {
	const callers = 16
	dsn := dsnFromEnv(t)
	db, err := openSQLEngine(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(callers + 2)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	table := uniqueTableName(t, "many")
	for _, q := range []string{
		"CREATE TABLE " + table + " (id int primary key, c int4)",
		"INSERT INTO " + table + " VALUES (1, 7)",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	q := "SELECT c FROM " + table + " WHERE id = $1"

	var altered, alterDone atomic.Bool
	var before atomic.Int64 // calls answered with the int4, over all callers
	errs := make(chan error, callers)
	conns := make([]*sql.Conn, callers)
	var wg sync.WaitGroup
	for i := range callers {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
		t.Cleanup(func() { _ = conn.Close() })
		wg.Add(1)
		go func() {
			defer wg.Done()
			sawErr, after := false, 0
			for calls := 0; after < 100; calls++ {
				if ctx.Err() != nil {
					errs <- fmt.Errorf("caller %d: timed out after %d calls", i, calls)
					return
				}
				var s string
				doneBefore := alterDone.Load() // the ALTER had committed before this call began
				err := conn.QueryRowContext(ctx, q, 1).Scan(&s)
				switch {
				case err != nil && strings.Contains(err.Error(), "0A000") && !sawErr:
					sawErr = true
				case err != nil:
					errs <- fmt.Errorf("caller %d call %d: unexpected error (second 0A000 or another): %v", i, calls, err)
					return
				case s == "7" && !sawErr && !doneBefore:
					before.Add(1)
				case s == "10.0.0.1" && (sawErr || altered.Load()):
					after++
				default:
					errs <- fmt.Errorf("caller %d call %d: read %q (error seen: %v)", i, calls, s, sawErr)
					return
				}
			}
		}()
	}
	// Let every caller cache the statement and read a while, then change the type.
	for before.Load() < callers*20 {
		if ctx.Err() != nil {
			t.Fatal("callers did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	altered.Store(true)
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+table+" ALTER COLUMN c TYPE inet USING '10.0.0.1'::inet"); err != nil {
		t.Fatal(err)
	}
	alterDone.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	// One server statement for the query on every connection.
	for i, conn := range conns {
		var n int
		if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM pg_prepared_statements WHERE statement LIKE $1", "SELECT c FROM "+table+" %").Scan(&n); err != nil || n != 1 {
			t.Errorf("connection %d holds %d server statements for the query (err %v), want 1", i, n, err)
		}
	}
}

// The same on a shared pool: callers share connections, so a caller can meet the
// old statement once on each connection it lands on; every error is the 0A000 and
// there is at most one per connection, and every call after the storm reads the
// text.
func TestResultFormatsSchemaChangeOnASharedPool(t *testing.T) {
	const conns, callers = 4, 24
	db, err := openSQLEngine(dsnFromEnv(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	table := uniqueTableName(t, "pool")
	for _, q := range []string{
		"CREATE TABLE " + table + " (id int primary key, c int4)",
		"INSERT INTO " + table + " VALUES (1, 7)",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	q := "SELECT c FROM " + table + " WHERE id = $1"

	var alterDone atomic.Bool
	var failures, calls atomic.Int64
	var wg sync.WaitGroup
	bad := make(chan error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 300; n++ {
				var s string
				doneBefore := alterDone.Load() // the ALTER had committed before this call began
				err := db.QueryRowContext(ctx, q, 1).Scan(&s)
				calls.Add(1)
				switch {
				case err != nil && strings.Contains(err.Error(), "0A000"):
					failures.Add(1)
				case err != nil:
					bad <- fmt.Errorf("caller %d: %v", i, err)
					return
				case s != "7" && s != "10.0.0.1":
					bad <- fmt.Errorf("caller %d: read %q", i, s)
					return
				case s == "7" && doneBefore:
					bad <- fmt.Errorf("caller %d: reads the old type at call %d, begun after the ALTER committed", i, n)
					return
				}
			}
		}()
	}
	for calls.Load() < 200 {
		time.Sleep(2 * time.Millisecond)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+table+" ALTER COLUMN c TYPE inet USING '10.0.0.1'::inet"); err != nil {
		t.Fatal(err)
	}
	alterDone.Store(true)
	wg.Wait()
	close(bad)
	for err := range bad {
		t.Error(err)
	}
	if f := failures.Load(); f > conns {
		t.Errorf("%d calls failed with 0A000 on %d connections, want at most one per connection", f, conns)
	}
	var s string
	for range conns * 2 {
		if err := db.QueryRowContext(ctx, q, 1).Scan(&s); err != nil || s != "10.0.0.1" {
			t.Errorf("after the storm: %q err %v", s, err)
		}
	}
}
