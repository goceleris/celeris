//go:build postgres

package postgres_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	postgres "github.com/goceleris/celeris/driver/postgres"
)

// Commit over an open streaming Rows (bot ruling 2026-11-26, #1449 x #1452): nothing is sent, the Tx is done,
// the connection fails with a non-EOF error and is discarded, Commit matches ErrRowsOpen, a later Rollback is
// ErrTxDone, the open Rows ends with an error, a second session sees none of the Tx's writes, and a MaxOpen=1
// loop that never calls Rollback does not block. The direct-mode arm (no stream) commits normally.
func TestCommitOverOpenRowsEndsTx(t *testing.T) {
	dsn := dsnFromEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	p, err := openPoolEngine(dsn, postgres.WithMaxOpen(1))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	other, err := openPoolEngine(dsn, postgres.WithMaxOpen(2))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tbl := uniqueTableName(t, "commitrows")
	if _, err := other.ExecContext(ctx, "CREATE TABLE "+tbl+" (id int)"); err != nil {
		t.Fatal(err)
	}
	defer other.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+tbl)
	stream := !busyPoolOnLoop() == false
	for i := 0; i < 20; i++ {
		tx, err := p.BeginTx(ctx, nil) // MaxOpen=1: blocks for good if the previous iteration leaked its slot
		if err != nil {
			t.Fatalf("iteration %d BeginTx: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+tbl+" VALUES ($1)", i); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.QueryContext(ctx, busyStreamQ)
		if err != nil {
			t.Fatal(err)
		}
		rows.Next()
		cerr := tx.Commit()
		var n int64
		if err := other.QueryRow(ctx, "SELECT count(*) FROM "+tbl+" WHERE id = $1", i).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if !stream {
			if cerr != nil {
				t.Fatalf("iteration %d: direct-mode Commit: %v", i, cerr)
			}
			if n != 1 {
				t.Fatalf("iteration %d: direct-mode Commit: the row is not visible to a second session", i)
			}
			_ = rows.Close()
			continue
		}
		if !errors.Is(cerr, postgres.ErrRowsOpen) {
			t.Fatalf("iteration %d: Commit over an open Rows: %v, want ErrRowsOpen", i, cerr)
		}
		if n != 0 {
			t.Fatalf("iteration %d: a second session sees %d row(s) of the Tx that was never committed", i, n)
		}
		if err := tx.Rollback(); !errors.Is(err, postgres.ErrTxDone) {
			t.Fatalf("iteration %d: Rollback after Commit: %v, want ErrTxDone", i, err)
		}
		for rows.Next() {
		}
		if rerr := rows.Err(); rerr == nil || rerr == io.EOF || !errors.Is(rerr, postgres.ErrClosed) || !errors.Is(rerr, io.ErrUnexpectedEOF) {
			t.Fatalf("iteration %d: the open Rows ended with Err = %v, want an error matching ErrClosed and io.ErrUnexpectedEOF", i, rerr)
		}
		_ = rows.Close()
	}
}
