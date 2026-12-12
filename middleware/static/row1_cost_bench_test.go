package static

import (
	"errors"
	"fmt"
	"hash/crc32"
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
// r3 (GOBROW1-r3): the same file runs on every arm, the v1.5.11 tag included,
// and it depends on nothing the tag lacks: no ETag format and no function of
// static.go. For each row one warm-up GET with no conditional header goes
// through the same dispatch the row uses; the ETag response header the arm
// itself returned is the If-None-Match of the 304 rows. Before a row is timed
// one request is checked: a 304 row must answer 304 with an empty body, a 200
// row 200 with the 4096 bytes of the file. A row whose check fails in an arm is
// NOT timed there (no loop, valid=0) and the process goes on; what the arm
// served is reported in every case.
//
// Metrics of each row: status and bodylen (the response of the row's request,
// as served), bodycrc (CRC-32 of its body), wstatus, wbodylen, wbodycrc (the
// warm-up response), etagcrc (CRC-32 of the warm-up's ETag header, 0 if none),
// valid (1 when the check passed), fsmagic (the filesystem the files are on)
// and openat2 (1 when the kernel answers openat2 there).
func BenchmarkRow1Cost(b *testing.B) {
	file4k := make([]byte, 4096)
	crc4k := crc32.ChecksumIEEE(file4k)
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
		if err := os.WriteFile(file, file4k, 0o600); err != nil {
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
				b.Run(fmt.Sprintf("%d/depth%d/%s", kind, depth, r.shape), func(b *testing.B) {
					path := "/" + r.path
					magic, openat2 := row1Facts(tmp)
					warm := row1Get(mw, path, nil)
					var hdr []string
					req, valid := row1Served{}, false
					if kind == 304 {
						if warm.status == 200 && warm.etag != "" {
							hdr = []string{"if-none-match", warm.etag}
						}
						req = warm
						if hdr != nil {
							req = row1Get(mw, path, hdr)
						}
						valid = hdr != nil && req.status == 304 && req.bodyLen == 0
					} else {
						req = row1Get(mw, path, nil)
						valid = req.status == 200 && req.bodyLen == 4096 && req.bodyCRC == crc4k
					}
					if valid {
						row1BenchPath(b, mw, path, hdr...)
					} else {
						b.Logf("row %d depth %d %s NOT timed: status %d, %d body bytes, warm-up status %d with ETag %q", kind, depth, r.shape, req.status, req.bodyLen, warm.status, warm.etag)
					}
					v := 0.0
					if valid {
						v = 1
					}
					b.ReportMetric(float64(req.status), "status")
					b.ReportMetric(float64(req.bodyLen), "bodylen")
					b.ReportMetric(float64(req.bodyCRC), "bodycrc")
					b.ReportMetric(float64(warm.status), "wstatus")
					b.ReportMetric(float64(warm.bodyLen), "wbodylen")
					b.ReportMetric(float64(warm.bodyCRC), "wbodycrc")
					etagCRC := 0.0
					if warm.etag != "" {
						etagCRC = float64(crc32.ChecksumIEEE([]byte(warm.etag)))
					}
					b.ReportMetric(etagCRC, "etagcrc")
					b.ReportMetric(v, "valid")
					b.ReportMetric(float64(magic), "fsmagic")
					b.ReportMetric(float64(openat2), "openat2")
				})
			}
		}
	}
}

// row1Served is what a request through the middleware got: the status (the
// code of the HTTPError when the chain returned one), the body length and the
// CRC-32 of the body, and the ETag header.
type row1Served struct {
	status  int
	bodyLen int
	bodyCRC uint32
	etag    string
}

// row1Get makes one request through the middleware, the way a row does, and
// returns what it got.
func row1Get(mw celeris.HandlerFunc, path string, hdr []string) row1Served {
	noop := func(_ *celeris.Context) error { return nil }
	opts := []celeristest.Option{celeristest.WithHandlers(mw, noop)}
	for i := 0; i+1 < len(hdr); i += 2 {
		opts = append(opts, celeristest.WithHeader(hdr[i], hdr[i+1]))
	}
	ctx, rec := celeristest.NewContext("GET", path, opts...)
	defer celeristest.ReleaseContext(ctx)
	err := ctx.Next()
	s := row1Served{status: rec.StatusCode, bodyLen: len(rec.Body), bodyCRC: crc32.ChecksumIEEE(rec.Body)}
	var he *celeris.HTTPError
	switch {
	case errors.As(err, &he):
		s.status = he.Code
	case err != nil:
		s.status = -1
	}
	for _, h := range rec.Headers {
		if strings.EqualFold(h[0], "etag") {
			s.etag = strings.Clone(h[1])
			break
		}
	}
	return s
}
