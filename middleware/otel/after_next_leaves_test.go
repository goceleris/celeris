package otel

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/goceleris/celeris"
)

// TestOtelAResponseThatHasAlreadyLeft: on the Std engine the response is on
// the wire as soon as the handler writes it. The middleware must therefore
// (a) put the trace-context header on the response before Next, so the client
// has it, and (b) still record the handler's status and byte count on the
// span and the duration and response-size metrics, which it reads after Next.
// The records are checked from the second request on the same connection,
// which starts only after the first handler chain has returned.
func TestOtelAResponseThatHasAlreadyLeft(t *testing.T) {
	tp, exp := newTestTP()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.Use(New(Config{TracerProvider: tp, MeterProvider: mp, Propagators: propagation.TraceContext{}}))
	s.GET("/ok", func(c *celeris.Context) error { return c.String(201, "twelve bytes") })
	s.GET("/next", func(c *celeris.Context) error { return c.String(200, "next") })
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

	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxConnsPerHost: 1}}
	get := func(path string) *http.Response {
		t.Helper()
		var resp *http.Response
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; {
			resp, err = cl.Get("http://" + ln.Addr().String() + path)
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	resp := get("/ok")
	tpHeader := resp.Header.Get("Traceparent")
	if tpHeader == "" {
		t.Error("the response the client received has no traceparent header")
	}
	get("/next") // the first handler chain has returned once this is served

	var found bool
	for _, sp := range exp.GetSpans() {
		if sp.Name != "GET /ok" {
			continue
		}
		found = true
		if got := sp.SpanContext.TraceID().String(); tpHeader != "" && !strings.Contains(tpHeader, got) {
			t.Errorf("traceparent %q does not carry the span's trace id %s", tpHeader, got)
		}
		attrs := map[attribute.Key]attribute.Value{}
		for _, a := range sp.Attributes {
			attrs[a.Key] = a.Value
		}
		if v := attrs["http.response.status_code"]; v.AsInt64() != 201 {
			t.Errorf("span status code = %v, want 201", v.AsInt64())
		}
		if v := attrs["http.response.body.size"]; v.AsInt64() != int64(len("twelve bytes")) {
			t.Errorf("span body size = %v, want %d", v.AsInt64(), len("twelve bytes"))
		}
	}
	if !found {
		t.Fatal("no ended span GET /ok once the next request was served")
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	seen := map[string]uint64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
				for _, dp := range h.DataPoints {
					seen[m.Name] += dp.Count
				}
			}
			if h, ok := m.Data.(metricdata.Histogram[int64]); ok {
				for _, dp := range h.DataPoints {
					seen[m.Name] += dp.Count
				}
			}
		}
	}
	for _, name := range []string{"http.server.request.duration", "http.server.response.body.size"} {
		if seen[name] < 1 {
			t.Errorf("no %s data point after the response (seen %v)", name, seen)
		}
	}
}
