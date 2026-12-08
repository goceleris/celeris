package std

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"

	"golang.org/x/net/http2"
)

// uploadOKHandler answers every stream 200 at once.
type uploadOKHandler struct{}

func (uploadOKHandler) HandleStream(_ context.Context, s *stream.Stream) error {
	return s.ResponseWriter.WriteResponse(s, 200, [][2]string{{"content-type", "text/plain"}}, []byte("ok"))
}

// TestH2CSmallWindowUpload: a request body larger than a small
// Config.InitialWindowSize must still be accepted. The x/net server enforces
// the stream window it advertises from the moment it sends SETTINGS, while a
// client sends its first flight assuming the protocol default of 65535 before
// it has read them, so a window below 65535 reset such uploads with
// FLOW_CONTROL_ERROR. The std engine therefore advertises at least 65535.
//
// Each window is tried on fresh connections, because a connection whose
// client happened to read SETTINGS first passes either way.
func TestH2CSmallWindowUpload(t *testing.T) {
	const (
		bodySize = 3 << 20
		tries    = 30
	)
	body := bytes.Repeat([]byte("x"), bodySize)
	for _, window := range []uint32{16384, 32768, 65534} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			_, addr := startH2CEngineWith(t, uploadOKHandler{}, nil, func(c *resource.Config) {
				c.InitialWindowSize = window
				c.MaxRequestBodySize = 16 << 20
			})
			failed := 0
			var first error
			for range tries {
				tr := &http2.Transport{ //nolint:staticcheck // SA1019: the x/net client is the one that sends before it reads SETTINGS.
					AllowHTTP: true, //nolint:staticcheck // SA1019: as above.
					DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) { //nolint:staticcheck // SA1019: as above.
						return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
					},
				}
				req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/up", bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				resp, err := tr.RoundTrip(req.WithContext(ctx)) //nolint:staticcheck // SA1019: as above.
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != 200 {
						err = fmt.Errorf("status %d", resp.StatusCode)
					}
				}
				cancel()
				tr.CloseIdleConnections() //nolint:staticcheck // SA1019: as above.
				if err != nil {
					failed++
					if first == nil {
						first = err
					}
				}
			}
			if failed != 0 {
				t.Errorf("InitialWindowSize %d: %d of %d %d-byte POSTs failed, first: %v", window, failed, tries, bodySize, first)
			}
		})
	}
}
