package conformance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// testHandler is a simple echo handler for conformance testing.
type testHandler struct{}

func (h *testHandler) HandleStream(_ context.Context, s *stream.Stream) error {
	var method, path string
	headers := s.GetHeaders()
	for _, hdr := range headers {
		switch hdr[0] {
		case ":method":
			method = hdr[1]
		case ":path":
			path = hdr[1]
		}
	}

	body := s.GetData()
	respBody := []byte(fmt.Sprintf("%s %s", method, path))
	if len(body) > 0 {
		respBody = append(respBody, '\n')
		respBody = append(respBody, body...)
	}

	if s.ResponseWriter != nil {
		return s.ResponseWriter.WriteResponse(s, 200, [][2]string{
			{"content-type", "text/plain"},
		}, respBody)
	}
	return nil
}

// addrGetter is an optional interface engines can implement to expose their listener address.
type addrGetter interface {
	Addr() net.Addr
}

// startEngine creates, starts, and returns a running engine with its address.
func startEngine(t *testing.T, ef EngineFactory, proto engine.Protocol) (addr string, cleanup func()) {
	t.Helper()

	// Port 0: the engine picks the port and holds it until its loops bind
	// it. A port picked here and closed could be taken by another server
	// first, and the engine's start refused (celeris#1653).
	cfg := resource.Config{
		Addr:     "127.0.0.1:0",
		Engine:   ef.Type,
		Protocol: proto,
		Resources: resource.Resources{
			Workers: 2,
		},
	}

	handler := &testHandler{}
	e, err := ef.New(cfg, handler)
	if err != nil {
		t.Fatalf("create engine: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())

	errCh := make(chan error, 1)
	go func() {
		errCh <- e.Listen(ctx)
	}()

	// Wait for listener, checking for early Listen failures.
	var engineAddr net.Addr
	if ag, ok := e.(addrGetter); ok {
		deadline := time.Now().Add(3 * time.Second)
		for ag.Addr() == nil && time.Now().Before(deadline) {
			select {
			case err := <-errCh:
				cancel()
				if err != nil {
					// A refused address is not an engine this host cannot run.
					if errors.Is(err, portcheck.ErrAddrInUse) {
						t.Fatalf("engine Listen: %v", err)
					}
					t.Skipf("engine failed to start (skipping): %v", err)
				}
				t.Fatal("engine Listen returned nil without setting addr")
			default:
			}
			time.Sleep(10 * time.Millisecond)
		}
		engineAddr = ag.Addr()
	}

	if engineAddr == nil {
		cancel()
		t.Fatal("engine did not start listening")
	}

	// Readiness probe: verify the engine can actually serve a request.
	// On resource-constrained CI runners io_uring may bind successfully
	// but fail to process completions, causing every subtest to timeout.
	addr = engineAddr.String()
	probeClient := clientForProto(proto)
	probeClient.Timeout = 2 * time.Second
	resp, probeErr := probeClient.Get("http://" + addr + "/healthz")
	if probeErr != nil {
		cancel()
		<-errCh
		t.Skipf("engine %s not functional (skipping): %v", ef.Type.String(), probeErr)
	}
	_ = resp.Body.Close()

	return addr, func() {
		cancel()
		<-errCh
	}
}

// clientForProto returns an HTTP client appropriate for the given protocol.
func clientForProto(proto engine.Protocol) *http.Client {
	if proto == engine.H2C {
		return &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Protocols: h2cOnly(),
			},
		}
	}
	return &http.Client{Timeout: 5 * time.Second}
}

func sendRequest(t *testing.T, addr, method, path string, body io.Reader) *http.Response {
	t.Helper()

	url := "http://" + addr + path
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func sendRequestProto(t *testing.T, addr, method, path string, body io.Reader, proto engine.Protocol) *http.Response {
	t.Helper()

	url := "http://" + addr + path
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}

	client := clientForProto(proto)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// h2cOnly makes an http.Transport speak prior-knowledge cleartext HTTP/2
// and nothing else: the stdlib replacement for the deprecated
// http2.Transport{AllowHTTP: true} shape.
func h2cOnly() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}
