package celeris_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/csrf"
	"github.com/goceleris/celeris/middleware/secure"
)

// The std engine with a TLS listener (tls.NewListener through StartWithListener,
// the in-process HTTPS path of the README) and Config.MaxConns set: net/http
// recognises TLS by the concrete *tls.Conn it accepted, so the limit must not
// wrap what the listener returns. A request over it is TLS (Request.TLS set,
// IsTLS true, scheme https), the csrf cookie is Secure and secure sends HSTS,
// with a limit as without one, and the limit still counts the connections.

func mcTLSCert(t *testing.T) tls.Certificate {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

// mcStartTLS starts a std server over a TLS listener (ALPN h2 and http/1.1) with
// MaxConns limit and returns its address.
func mcStartTLS(t *testing.T, limit int, reg func(*celeris.Server)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tln := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{mcTLSCert(t)}, NextProtos: []string{"h2", "http/1.1"}})
	s := celeris.New(celeris.Config{Engine: celeris.Std, MaxConns: limit})
	reg(s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, tln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("Start did not return")
		}
	})
	return ln.Addr().String()
}

func mcTLSGet(t *testing.T, cl *http.Client, url string) (*http.Response, string) {
	t.Helper()
	var lastErr error
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
		resp, err := cl.Get(url)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp, string(b)
		}
		lastErr = err
	}
	t.Fatalf("GET %s: %v", url, lastErr)
	return nil, ""
}

func TestMaxConnsStdTLSListenerKeepsTLS(t *testing.T) {
	for _, limit := range []int{0, 4} {
		name := "unlimited"
		if limit > 0 {
			name = "limited"
		}
		t.Run(name, func(t *testing.T) {
			addr := mcStartTLS(t, limit, func(s *celeris.Server) {
				s.Use(secure.New())
				s.Use(csrf.New())
				s.GET("/tls", func(c *celeris.Context) error {
					return c.String(200, "tls=%v scheme=%s", c.IsTLS(), c.Scheme())
				})
			})
			tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: true}
			defer tr.CloseIdleConnections()
			cl := &http.Client{Timeout: 5 * time.Second, Transport: tr}
			resp, body := mcTLSGet(t, cl, "https://"+addr+"/tls")
			if body != "tls=true scheme=https" {
				t.Errorf("limit %d: body %q, want %q", limit, body, "tls=true scheme=https")
			}
			if resp.TLS == nil {
				t.Errorf("limit %d: the client saw no TLS", limit)
			}
			if hsts := resp.Header.Get("Strict-Transport-Security"); hsts == "" {
				t.Errorf("limit %d: no Strict-Transport-Security over TLS", limit)
			}
			var secureCookie bool
			for _, c := range resp.Cookies() {
				if strings.HasPrefix(c.Name, "_csrf") {
					secureCookie = c.Secure
				}
			}
			if !secureCookie {
				t.Errorf("limit %d: the csrf cookie is not Secure over TLS (cookies %v)", limit, resp.Cookies())
			}
		})
	}
}

// HTTP/2 over TLS through the std engine with a limit: ALPN reaches net/http,
// which serves h2 itself.
func TestMaxConnsStdTLSListenerHTTP2(t *testing.T) {
	addr := mcStartTLS(t, 4, func(s *celeris.Server) {
		s.GET("/p", func(c *celeris.Context) error { return c.String(200, "%s", c.Protocol()) })
	})
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: true}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Timeout: 5 * time.Second, Transport: tr}
	resp, body := mcTLSGet(t, cl, "https://"+addr+"/p")
	if resp.ProtoMajor != 2 {
		t.Errorf("negotiated %s, want HTTP/2", resp.Proto)
	}
	if !strings.Contains(body, "2") {
		t.Errorf("protocol seen by the handler: %q", body)
	}
}

// With a TLS listener the limit still counts: with MaxConns 1 a second TLS
// connection waits until the first closes, and the slot comes back.
func TestMaxConnsStdTLSListenerCounts(t *testing.T) {
	addr := mcStartTLS(t, 1, func(s *celeris.Server) {
		s.GET("/p", func(c *celeris.Context) error { return c.String(200, "ok") })
	})
	dial := func() *tls.Conn {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr,
			&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}})
		if err != nil {
			return nil
		}
		return c
	}
	get := func(c *tls.Conn, d time.Duration) bool {
		_ = c.SetDeadline(time.Now().Add(d))
		_, _ = io.WriteString(c, "GET /p HTTP/1.1\r\nHost: x\r\n\r\n")
		b := make([]byte, 1)
		_, err := c.Read(b)
		return err == nil
	}
	var a *tls.Conn
	for dl := time.Now().Add(10 * time.Second); a == nil && time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
		a = dial()
	}
	if a == nil || !get(a, 10*time.Second) {
		t.Fatal("the first TLS connection was not served")
	}
	// The kernel completes the handshake of the second only after the server
	// accepts it, so with the limit reached the TLS handshake waits.
	done := make(chan bool, 1)
	go func() {
		b := dial()
		if b == nil {
			done <- false
			return
		}
		defer func() { _ = b.Close() }()
		done <- get(b, 10*time.Second)
	}()
	select {
	case <-done:
		t.Fatal("a second TLS connection was served at a limit of 1")
	case <-time.After(500 * time.Millisecond):
	}
	_ = a.Close()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("the second TLS connection failed after the first closed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second TLS connection was not served after the first closed")
	}
}
