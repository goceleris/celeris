//go:build postgres && linux && largewrite

package postgres_test

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/driver/postgres"
	"github.com/goceleris/celeris/test/internal/largewrite"
)

// lwTarget is a client of one of the three ways to talk to the server: the
// native Pool, a database/sql Connector, and a database/sql Connector with
// WithStreaming (the only Connector that uses an event loop).
type lwTarget struct {
	exec  func(ctx context.Context, q string, args ...any) error
	query func(ctx context.Context, q string, args ...any) (n int64, size int64, sum string, err error)
	ping  func(ctx context.Context) error
}

func lwPool(t *testing.T, dsn string, srv *celeris.Server) lwTarget {
	var opts []postgres.Option
	if srv != nil {
		opts = append(opts, postgres.WithEngine(srv))
	}
	p, err := postgres.Open(dsn, opts...)
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return lwTarget{
		exec: func(ctx context.Context, q string, args ...any) error {
			_, err := p.ExecContext(ctx, q, args...)
			return err
		},
		query: func(ctx context.Context, q string, args ...any) (n, size int64, sum string, err error) {
			err = p.QueryRow(ctx, q, args...).Scan(&n, &size, &sum)
			return
		},
		ping: p.Ping,
	}
}

func lwSQL(t *testing.T, dsn string, srv *celeris.Server, streaming bool) lwTarget {
	c, err := postgres.NewConnector(dsn)
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if srv != nil {
		c = c.WithEngine(srv)
	}
	if streaming {
		c = c.WithStreaming()
	}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })
	return lwTarget{
		exec: func(ctx context.Context, q string, args ...any) error {
			_, err := db.ExecContext(ctx, q, args...)
			return err
		},
		query: func(ctx context.Context, q string, args ...any) (n, size int64, sum string, err error) {
			err = db.QueryRowContext(ctx, q, args...).Scan(&n, &size, &sum)
			return
		},
		ping: db.PingContext,
	}
}

// TestLargeWrite inserts a bytea of 5, 32, 63 and 65 MiB in every row of the
// situation table (test/internal/largewrite) with the native Pool, with a
// database/sql Connector, and with a database/sql Connector WithStreaming.
//
// A client on a driver loop (a Connector with WithStreaming, and a Pool opened
// WithEngine in the cases the table names) accepts up to
// 64 MiB and refuses 65 MiB with an error that names the limit and matches
// ErrQueueFull, sending nothing; a client on a net.Conn (the Pool and the
// Connector by default) has no limit. Either way the next statement works, a
// refused value is not stored, and an accepted one is checked on the server by
// its length and md5 (the value is not read back: a 65 MiB bytea is 130 MiB as
// text).
//
// The test is behind the largewrite tag, apart from the other conformance runs:
// it moves about 165 MiB through every one of the 33 clients of each kind.
func TestLargeWrite(t *testing.T) {
	dsn := dsnFromEnv(t)
	setup, err := sql.Open(driverName, dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = setup.Close() })
	table := uniqueTableName(t, "largewrite")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// UNLOGGED and EXTERNAL: no WAL, and no attempt to compress random bytes.
	for _, q := range []string{
		fmt.Sprintf("CREATE UNLOGGED TABLE %s (id bigint primary key, v bytea)", table),
		fmt.Sprintf("ALTER TABLE %s ALTER COLUMN v SET STORAGE EXTERNAL", table),
	} {
		if _, err := setup.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = setup.ExecContext(ctx, "DROP TABLE IF EXISTS "+table)
	})

	insert := fmt.Sprintf("INSERT INTO %s (id, v) VALUES ($1, $2)", table)
	stat := fmt.Sprintf("SELECT count(*)::int8, coalesce(max(length(v)), 0)::int8, coalesce(max(md5(v)), '') FROM %s WHERE id = $1", table)
	del := fmt.Sprintf("DELETE FROM %s WHERE id = $1", table)
	var nextID int64

	check := func(t *testing.T, onLoop bool, c lwTarget) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		for _, n := range largewrite.Sizes {
			nextID++
			id := nextID
			payload := largewrite.Payload(n)
			err := c.exec(ctx, insert, id, payload)
			rows, size, sum, qerr := c.query(ctx, stat, id)
			if qerr != nil {
				t.Fatalf("%d MiB: the statement after the write: %v", n>>20, qerr)
			}
			if onLoop && largewrite.OverLimit(n) {
				if cerr := largewrite.CheckOverLimitError(err, postgres.ErrQueueFull); cerr != nil {
					t.Fatalf("%d MiB: %v", n>>20, cerr)
				}
				if rows != 0 {
					t.Fatalf("%d MiB: the refused write left %d rows (%d bytes)", n>>20, rows, size)
				}
			} else {
				if err != nil {
					t.Fatalf("%d MiB: INSERT: %v", n>>20, err)
				}
				want := md5.Sum(payload)
				if rows != 1 || size != int64(n) || sum != hex.EncodeToString(want[:]) {
					t.Fatalf("%d MiB: the server has %d rows, length %d, md5 %s; want 1 row, length %d, md5 %x", n>>20, rows, size, sum, n, want)
				}
				if err := c.exec(ctx, del, id); err != nil {
					t.Fatalf("%d MiB: DELETE: %v", n>>20, err)
				}
			}
			if err := c.ping(ctx); err != nil {
				t.Fatalf("%d MiB: ping after the write: %v", n>>20, err)
			}
		}
	}

	t.Run("pool", func(t *testing.T) {
		// Without WithEngine the Pool dials net.Conns.
		largewrite.Run(t, func(t *testing.T, srv *celeris.Server) lwTarget { return lwPool(t, dsn, srv) },
			func(t *testing.T, row largewrite.Row, c lwTarget) { check(t, row.EngineLoop(), c) })
	})
	// A Connector dials direct connections unless it is WithStreaming, and
	// WithEngine has no effect on them: no client of this kind is on a loop.
	t.Run("sql-default", func(t *testing.T) {
		largewrite.Run(t, func(t *testing.T, srv *celeris.Server) lwTarget { return lwSQL(t, dsn, srv, false) },
			func(t *testing.T, _ largewrite.Row, c lwTarget) { check(t, false, c) })
	})
	t.Run("sql-streaming", func(t *testing.T) {
		largewrite.Run(t, func(t *testing.T, srv *celeris.Server) lwTarget { return lwSQL(t, dsn, srv, true) },
			func(t *testing.T, row largewrite.Row, c lwTarget) { check(t, row.StreamingConnectorOnLoop(), c) })
	})
}
