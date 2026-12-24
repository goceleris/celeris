package compress

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770 (F1 of the read): a handler calls sw.WriteHeader itself and then wraps
// the writer, cs := NewCompressedStream(sw, "gzip"); cs.Write(...); cs.Close(). The
// CompressedStream's own head (ensureHead, sent because cs.WriteHeader was not called)
// is a SECOND head: the engines send nothing for it (a second final head sends
// nothing and returns nil), so the response has ONE head (h1: one status line; h2c:
// one HEADERS frame) and a decodable gzip body, on every engine.
func TestCompressedStreamAfterStreamWriterHeader1770(t *testing.T) {
	const payload = "second head probe, repeated: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.GET("/x", func(c *celeris.Context) error {
					sw := c.StreamWriter()
					if sw == nil {
						return celeris.NewHTTPError(500, "no stream writer")
					}
					if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}, {"content-encoding", "gzip"}}); err != nil {
						return err
					}
					cs := NewCompressedStream(sw, "gzip")
					if _, err := cs.Write([]byte(payload)); err != nil {
						return err
					}
					return cs.Close()
				})
				return s
			}, nativetest.Options[*celeris.Server]{})
			decode := func(t *testing.T, raw []byte) {
				t.Helper()
				zr, err := gzip.NewReader(bytes.NewReader(raw))
				if err != nil {
					t.Fatalf("not gzip (%d bytes %q): %v", len(raw), raw, err)
				}
				got, err := io.ReadAll(zr)
				if err != nil || string(got) != payload {
					t.Errorf("decoded %q, error %v", got, err)
				}
			}
			t.Run("h1", func(t *testing.T) {
				conn, err := net.DialTimeout("tcp", r.Addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				_, _ = conn.Write([]byte("GET /x HTTP/1.1\r\nHost: x\r\n\r\n"))
				_ = conn.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
				raw, _ := io.ReadAll(conn)
				if n := strings.Count(string(raw), "HTTP/1.1 "); n != 1 {
					t.Errorf("%d status lines on the wire, want 1: %q", n, raw)
				}
				resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
				if err != nil {
					t.Fatalf("the response does not parse: %v (%q)", err, raw)
				}
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Errorf("the body does not read cleanly: %v", err)
				}
				decode(t, body)
			})
			t.Run("h2c", func(t *testing.T) {
				conn, err := net.DialTimeout("tcp", r.Addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				fr := http2.NewFramer(conn, conn)
				_, _ = conn.Write([]byte(http2.ClientPreface))
				_ = fr.WriteSettings()
				var hb bytes.Buffer
				enc := hpack.NewEncoder(&hb)
				for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", r.Addr}, {":path", "/x"}} {
					_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
				}
				_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
				heads, ended := 0, false
				var body []byte
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				for !ended {
					f, err := fr.ReadFrame()
					if err != nil {
						t.Fatalf("reading frames: %v (heads %d)", err, heads)
					}
					switch f := f.(type) {
					case *http2.SettingsFrame:
						if !f.IsAck() {
							_ = fr.WriteSettingsAck()
						}
					case *http2.HeadersFrame:
						if f.StreamID == 1 {
							heads++
						}
						ended = ended || f.StreamEnded()
					case *http2.DataFrame:
						body = append(body, f.Data()...)
						ended = ended || f.StreamEnded()
					case *http2.RSTStreamFrame:
						t.Fatalf("RST_STREAM %v", f.ErrCode)
					}
				}
				if heads != 1 {
					t.Errorf("%d HEADERS frames, want 1", heads)
				}
				decode(t, body)
			})
		})
	}
}
