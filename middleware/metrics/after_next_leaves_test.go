package metrics_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/metrics"
)

// TestMetricsCountAResponseThatHasAlreadyLeft: on the Std engine the response
// is on the wire as soon as the handler writes it, and the metrics middleware
// reads the status and BytesWritten after Next. The request must still be
// recorded under the handler's status with the bytes it wrote, and the
// in-flight gauge must be back to zero, by the time the next request on the
// same connection (a scrape) is served.
func TestMetricsCountAResponseThatHasAlreadyLeft(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.Use(metrics.New(metrics.Config{Registry: reg}))
	s.GET("/ok", func(c *celeris.Context) error { return c.String(201, "twelve bytes") })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop within 10s")
		}
	}()

	// One connection: the scrape is read only after the handler chain of
	// the first request has returned.
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxConnsPerHost: 1}}
	base := "http://" + ln.Addr().String()
	get := func(path string) (int, string) {
		t.Helper()
		var resp *http.Response
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; {
			resp, err = cl.Get(base + path)
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	if st, body := get("/ok"); st != 201 || body != "twelve bytes" {
		t.Fatalf("GET /ok = %d %q", st, body)
	}

	// The scrape is the second request on the connection: the first
	// handler chain, the middleware's post-Next code included, has returned.
	_, scrape := get("/metrics")
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var total, respCount, respSum, active float64
	var sawStatus string
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			switch mf.GetName() {
			case "celeris_requests_total":
				total += m.GetCounter().GetValue()
				for _, l := range m.GetLabel() {
					if l.GetName() == "status" {
						sawStatus = l.GetValue()
					}
				}
			case "celeris_response_size_bytes":
				respCount += float64(m.GetHistogram().GetSampleCount())
				respSum += m.GetHistogram().GetSampleSum()
			case "celeris_active_requests":
				active = m.GetGauge().GetValue()
			}
		}
	}
	if total != 1 || sawStatus != "201" {
		t.Errorf("requests_total = %v with status %q, want 1 with status 201", total, sawStatus)
	}
	if respCount != 1 || respSum != float64(len("twelve bytes")) {
		t.Errorf("response_size_bytes count=%v sum=%v, want 1 and %d", respCount, respSum, len("twelve bytes"))
	}
	if active != 0 {
		t.Errorf("active_requests = %v after the response, want 0", active)
	}

	if !strings.Contains(scrape, `celeris_requests_total{method="GET",path="/ok",status="201"} 1`) {
		t.Errorf("/metrics lacks the request just answered: %.300q", scrape)
	}
}
