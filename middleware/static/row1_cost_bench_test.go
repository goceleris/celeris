package static

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// BenchmarkRow1Cost is the cost read of the lookup below the Root: the 304 and
// the 200 of a 4 KiB file 1, 3 and 5 elements below the Root (the file
// included), in four shapes:
//
//   - plain: no symlink anywhere;
//   - rellink: the first element of the path is a relative symlink that stays
//     inside the Root (at depth 1 it is the file);
//   - abslink: the same with an absolute target;
//   - linkroot: the Root is itself a symlink (current -> release).
//
// The 304 below a linked Root is also timed at depths 2 and 4.
//
// The same file runs on every arm: it uses only what the oldest arm has. Before
// a row is timed, one request is made and its status and body length are
// checked, so a row cannot be timed on another response than the one it names.
// The metrics "status", "bodylen", "fsmagic" (the filesystem the files are on)
// and "openat2" (1 when the kernel answers openat2 there) go with each row.
func BenchmarkRow1Cost(b *testing.B) {
	for _, depth := range []int{1, 2, 3, 4, 5} {
		tmp, err := filepath.EvalSymlinks(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		release := filepath.Join(tmp, "release")
		name := strings.Repeat("d/", depth-1) + "app.js"
		file := filepath.Join(release, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(file, make([]byte, 4096), 0o600); err != nil {
			b.Fatal(err)
		}
		mod := time.Unix(1_700_000_000, 0)
		if err := os.Chtimes(file, mod, mod); err != nil {
			b.Fatal(err)
		}
		current := filepath.Join(tmp, "current")
		if err := os.Symlink("release", current); err != nil {
			b.Fatal(err)
		}
		first, rest, deep := strings.Cut(name, "/")
		through := func(link, target string) string {
			if err := os.Symlink(target, filepath.Join(release, link)); err != nil {
				b.Fatal(err)
			}
			if deep {
				return link + "/" + rest
			}
			return link
		}
		for _, r := range []struct{ shape, root, path string }{
			{"plain", release, name},
			{"rellink", release, through("rl", first)},
			{"abslink", release, through("al", filepath.Join(release, first))},
			{"linkroot", current, name},
		} {
			mw := New(Config{Root: r.root, MaxAge: time.Hour})
			for _, kind := range []int{304, 200} {
				if depth%2 == 0 && (r.shape != "linkroot" || kind != 304) {
					continue
				}
				var hdr []string
				wantBody := 4096
				if kind == 304 {
					hdr = []string{"if-none-match", weakETag(mod, 4096)}
					wantBody = 0
				}
				b.Run(fmt.Sprintf("%d/depth%d/%s", kind, depth, r.shape), func(b *testing.B) {
					row1Check(b, mw, "/"+r.path, kind, wantBody, hdr)
					magic, openat2 := row1Facts(tmp)
					benchPath888(b, mw, "/"+r.path, hdr...)
					b.ReportMetric(float64(kind), "status")
					b.ReportMetric(float64(wantBody), "bodylen")
					b.ReportMetric(float64(magic), "fsmagic")
					b.ReportMetric(float64(openat2), "openat2")
				})
			}
		}
	}
}

// row1Check makes the request a row times, once, and stops the run unless it
// gets the status and body length the row is named for.
func row1Check(b *testing.B, mw celeris.HandlerFunc, path string, status, bodyLen int, hdr []string) {
	b.Helper()
	noop := func(_ *celeris.Context) error { return nil }
	opts := []celeristest.Option{celeristest.WithHandlers(mw, noop)}
	for i := 0; i+1 < len(hdr); i += 2 {
		opts = append(opts, celeristest.WithHeader(hdr[i], hdr[i+1]))
	}
	ctx, rec := celeristest.NewContext("GET", path, opts...)
	defer celeristest.ReleaseContext(ctx)
	if err := ctx.Next(); err != nil {
		b.Fatalf("GET %s: %v", path, err)
	}
	if rec.StatusCode != status || len(rec.Body) != bodyLen {
		b.Fatalf("GET %s: status %d with %d body bytes, want %d with %d", path, rec.StatusCode, len(rec.Body), status, bodyLen)
	}
}
