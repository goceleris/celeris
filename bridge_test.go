package celeris

import (
	"net/http"
	"testing"
)

func TestAdapt(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello from stdlib"))
	})

	adapted := Adapt(stdHandler)

	s, rw := newTestStream("GET", "/bridge")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "hello from stdlib" {
		t.Fatalf("expected 'hello from stdlib', got '%s'", string(rw.body))
	}
}

func TestAdaptFunc(t *testing.T) {
	adapted := AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("func"))
	})

	s, rw := newTestStream("GET", "/funcbridge")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if string(rw.body) != "func" {
		t.Fatalf("expected 'func', got '%s'", string(rw.body))
	}
}

func TestAdaptWithHeaders(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Custom") != "test" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	adapted := Adapt(stdHandler)

	s, rw := newTestStream("GET", "/bridge-headers")
	s.Headers = append(s.Headers, [2]string{"x-custom", "test"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
}

func TestAdaptContentLengthValidation(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Negative or invalid content-length should not crash.
		if r.ContentLength < 0 {
			t.Fatal("content-length should not be negative")
		}
		w.WriteHeader(http.StatusOK)
	})

	adapted := Adapt(stdHandler)

	// Test with negative content-length.
	s, rw := newTestStream("POST", "/cl-neg")
	s.Headers = append(s.Headers, [2]string{"content-length", "-1"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
}

func TestAdaptContentLengthInvalid(t *testing.T) {
	stdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Invalid content-length should result in 0 (default).
		if r.ContentLength != 0 {
			t.Fatalf("expected 0 for invalid CL, got %d", r.ContentLength)
		}
		w.WriteHeader(http.StatusOK)
	})

	adapted := Adapt(stdHandler)

	s, rw := newTestStream("POST", "/cl-invalid")
	s.Headers = append(s.Headers, [2]string{"content-length", "notanumber"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.handlers = []HandlerFunc{adapted}
	_ = c.Next()

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
}

func TestBridgeResponseBufferCap(t *testing.T) {
	w := &bridgeResponseWriter{}
	w.code = http.StatusOK

	// Write data below the cap — should succeed.
	data := make([]byte, 1024)
	_, err := w.Write(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the cap constant is 100MB.
	if maxBridgeResponseBytes != 100<<20 {
		t.Fatalf("expected 100MB cap, got %d", maxBridgeResponseBytes)
	}
}

func TestBridgeResponseOverflow(t *testing.T) {
	w := &bridgeResponseWriter{}
	w.code = http.StatusOK

	// Write exactly maxBridgeResponseBytes to fill the buffer.
	chunk := make([]byte, 1<<20) // 1 MB
	for range 100 {
		_, err := w.Write(chunk)
		if err != nil {
			t.Fatalf("unexpected error at fill: %v", err)
		}
	}

	// Buffer is now at 100MB. One more byte should fail.
	_, err := w.Write([]byte{0x01})
	if err == nil {
		t.Fatal("expected error when exceeding maxBridgeResponseBytes")
	}
	if err != errBridgeResponseTooLarge {
		t.Fatalf("expected errBridgeResponseTooLarge, got %v", err)
	}
}

// The request Adapt and AdaptFunc build carries the connection's peer address
// in RemoteAddr (celeris#1545), as net/http sets it on a server request. The
// address is the TCP peer: a client address the proxy middleware resolved
// (SetClientIP) does not replace it.
func TestAdaptRequestFields1545(t *testing.T) {
	const peer = "192.0.2.7:51234"
	type seen struct {
		remote, uri, proto, rawQuery string
		major, minor                 int
		bodyNil, tlsNil              bool
		length                       int64
	}
	var got seen
	record := func(_ http.ResponseWriter, r *http.Request) {
		got = seen{
			remote: r.RemoteAddr, uri: r.RequestURI, proto: r.Proto, rawQuery: r.URL.RawQuery,
			major: r.ProtoMajor, minor: r.ProtoMinor,
			bodyNil: r.Body == nil, tlsNil: r.TLS == nil, length: r.ContentLength,
		}
		if r.Body != nil {
			_ = r.Body.Close()
		}
	}
	for _, tc := range []struct {
		name  string
		adapt func(http.HandlerFunc) HandlerFunc
	}{
		{"Adapt", func(h http.HandlerFunc) HandlerFunc { return Adapt(h) }},
		{"AdaptFunc", AdaptFunc},
	} {
		for _, proto := range []uint8{1, 2} {
			t.Run(tc.name+"/h"+string(rune('0'+proto)), func(t *testing.T) {
				got = seen{}
				s, _ := newTestStream("GET", "/items/7?a=1")
				defer s.Release()
				s.RemoteAddr = peer
				s.SetProtoMajor(proto)
				c := acquireContext(s)
				defer releaseContext(c)
				c.SetClientIP("203.0.113.9")
				c.handlers = []HandlerFunc{tc.adapt(record)}
				if err := c.Next(); err != nil {
					t.Fatal(err)
				}
				if got.remote != peer {
					t.Errorf("RemoteAddr = %q, want the peer %q", got.remote, peer)
				}
				if c.ClientIP() != "203.0.113.9" {
					t.Fatalf("ClientIP = %q, the test needs the override in place", c.ClientIP())
				}
				if got.uri != "/items/7?a=1" || got.rawQuery != "a=1" {
					t.Errorf("RequestURI = %q, RawQuery = %q", got.uri, got.rawQuery)
				}
				wantProto, wantMajor := "HTTP/1.1", 1
				wantMinor := 1
				if proto == 2 {
					wantProto, wantMajor, wantMinor = "HTTP/2.0", 2, 0
				}
				if got.proto != wantProto || got.major != wantMajor || got.minor != wantMinor {
					t.Errorf("Proto = %q %d.%d, want %q %d.%d", got.proto, got.major, got.minor, wantProto, wantMajor, wantMinor)
				}
				if got.bodyNil {
					t.Error("Body is nil on a request without a body; net/http gives http.NoBody")
				}
				if !got.tlsNil {
					t.Error("TLS is set; the bridge does not see the connection's TLS state")
				}
				if got.length != 0 {
					t.Errorf("ContentLength = %d, want 0", got.length)
				}
			})
		}
	}
}

// A connection with no peer address gives an empty RemoteAddr, not a made-up one.
func TestAdaptRemoteAddrEmptyWithoutPeer1545(t *testing.T) {
	got := "unset"
	s, _ := newTestStream("GET", "/x")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	c.handlers = []HandlerFunc{Adapt(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.RemoteAddr }))}
	if err := c.Next(); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("RemoteAddr = %q, want empty", got)
	}
}
