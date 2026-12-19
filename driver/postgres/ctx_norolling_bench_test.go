package postgres

import (
	"context"
	"testing"
	"time"
)

// BenchmarkPoolQueryRollingMode is BenchmarkPoolQueryCtxKinds for the two modes of
// the read deadline (rollingReadDeadline): true arms nothing for a statement that
// answers inside the bound (one rolling deadline per bound); false arms the
// context's watch (context.AfterFunc, and its stop) for every statement.
func BenchmarkPoolQueryRollingMode(b *testing.B) {
	for _, rolling := range []bool{true, false} {
		for _, kind := range []string{"cancel", "timeout"} {
			name := "rolling=false/"
			if rolling {
				name = "rolling=true/"
			}
			b.Run(name+kind, func(b *testing.B) {
				old := rollingReadDeadline
				rollingReadDeadline = rolling
				defer func() { rollingReadDeadline = old }()
				p := rowsBenchPool(b)
				var ctx context.Context
				var cancel context.CancelFunc
				if kind == "cancel" {
					ctx, cancel = context.WithCancel(context.Background())
				} else {
					ctx, cancel = context.WithTimeout(context.Background(), time.Hour)
				}
				defer cancel()
				var v int64
				query := func() {
					rows, err := p.QueryContext(ctx, "SELECT 7")
					if err != nil {
						b.Fatal(err)
					}
					if rows.Next() {
						if err := rows.Scan(&v); err != nil {
							b.Fatal(err)
						}
					}
					_ = rows.Close()
				}
				query() // dial
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					query()
				}
			})
		}
	}
}
