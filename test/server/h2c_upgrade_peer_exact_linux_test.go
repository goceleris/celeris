//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
)

// exactPeerReq1543 runs one h2c upgrade (stream 1) and a GET on stream 3, and returns
// the client's own local address with both bodies.
func exactPeerReq1543(addr string, xff string) (local, b1, b3 string, err error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	local = conn.LocalAddr().String()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	extra := ""
	if xff != "" {
		extra = "X-Forwarded-For: " + xff + "\r\n"
	}
	_, _ = fmt.Fprintf(conn, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n%s\r\n", extra)
	br := bufio.NewReader(conn)
	st, e := br.ReadString('\n')
	if e != nil || !strings.Contains(st, "101") {
		err = fmt.Errorf("no 101: %q %v", st, e)
		return
	}
	for {
		l, e := br.ReadString('\n')
		if e != nil {
			err = e
			return
		}
		if l == "\r\n" {
			break
		}
	}
	_, _ = conn.Write([]byte(http2.ClientPreface))
	fr := http2.NewFramer(conn, br)
	_ = fr.WriteSettings()
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	for _, f := range [][2]string{{":method", "GET"}, {":path", "/who"}, {":scheme", "http"}, {":authority", "x"}} {
		_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
	}
	if xff != "" {
		_ = enc.WriteField(hpack.HeaderField{Name: "x-forwarded-for", Value: xff})
	}
	_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 3, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
	bodies := map[uint32]*bytes.Buffer{1: {}, 3: {}}
	done := map[uint32]bool{}
	for len(done) < 2 {
		f, e := fr.ReadFrame()
		if e != nil {
			err = e
			break
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.HeadersFrame:
			if f.StreamEnded() {
				done[f.StreamID] = true
			}
		case *http2.DataFrame:
			if bodies[f.StreamID] != nil {
				bodies[f.StreamID].Write(f.Data())
			}
			if f.StreamEnded() {
				done[f.StreamID] = true
			}
		case *http2.RSTStreamFrame:
			done[f.StreamID] = true
		}
	}
	return local, bodies[1].String(), bodies[3].String(), err
}

// Every upgrade connection, sync and async handlers, must see ITS OWN client
// address (exact host:port) on stream 1 and stream 3: a peer left over from a
// previous connection would show another port.
func TestH2CUpgradeStreamsSeeTheirOwnPeerOnEveryEngine(t *testing.T) {
	for _, e := range engines761 {
		for _, async := range []bool{false, true} {
			for _, trusted := range []bool{false, true} {
				name := fmt.Sprintf("%s/async=%v/trusted=%v", e.name, async, trusted)
				t.Run(name, func(t *testing.T) {
					cfg := celeris.Config{Engine: e.eng, AsyncHandlers: async}
					xff := ""
					wantIP := "127.0.0.1"
					if trusted {
						cfg.TrustedProxies = []string{"127.0.0.0/8"}
						xff = "203.0.113.9"
						wantIP = xff
					}
					addr := startServerConfig421(t, cfg, func(s *celeris.Server) {
						s.GET("/who", func(c *celeris.Context) error {
							return c.String(200, "REMOTE<%s> IP<%s>", c.RemoteAddr(), c.ClientIP())
						})
					})
					bad := 0
					for i := 0; i < 50; i++ {
						local, b1, b3, err := exactPeerReq1543(addr, xff)
						want := fmt.Sprintf("REMOTE<%s> IP<%s>", local, wantIP)
						if err != nil || b1 != want || b3 != want {
							bad++
							if bad <= 2 {
								t.Errorf("conn %d: want %q; stream1 %q stream3 %q err %v", i, want, b1, b3, err)
							}
						}
					}
					if bad > 0 {
						t.Errorf("%d of 50 connections wrong", bad)
					}
				})
			}
		}
	}
}
