//go:build linux

package celeris_test

// celeris#1598: a handler takes its StreamWriter, writes a response (and closes
// it, or leaves the end to the engine: the probe's two tables), hands the writer
// to a goroutine and returns WITHOUT Detach. The
// goroutine calls it at one of three moments while the same kept-alive
// connection carries request 2:
//
//   - M1, the gap: after response 1 reached the client, before request 2 is sent;
//   - M2: inside request 2's handler, before it writes anything;
//   - M3: inside request 2's handler, between its two chunks (stream) or after
//     its Blob (plain).
//
// barrier rows make request 2's handler wait for the late call; race rows fire it
// and go on after a spin of 0 to 100 µs. Request 2 and a GET /ping behind it are
// compared byte for byte with two clean reference rounds (the Date value
// normalised). Before the fix, on epoll, io_uring and Adaptive every late write
// returned nil and its bytes landed in request 2's response (before its status
// line, inside its chunked body, or after it) in every barrier round and in 21
// to 40 of 40 race rounds (probe-latewrite-h1). The std engine is the reference.
// Every late call must return ErrStreamEnded and request 2 must be exact.

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

var kw1598Engines = append([]dw1577Engine{{"std", celeris.Std}}, dw1577Engines...)

// kw1598Round is one round: its row's shape and the channels that order the late
// call against request 2's handler.
type kw1598Round struct {
	variant, moment string // "stream" or "plain"; "M1", "M2" or "M3"
	barrier, spawn  bool
	second          bool // the handler answers through a second writer, the goroutine keeps the first
	noClose         bool // request 1 does not Close its writer: the engine ends the response at the handler's end
	spin            time.Duration
	fire, ack       chan struct{}
	late            chan map[string]error
	r1, r2          chan string // the handlers' RemoteAddr, and errors of their own
}

type kw1598Server struct {
	addr   string
	mu     sync.Mutex
	rounds map[int]*kw1598Round
	next   int
}

func (s *kw1598Server) round(c *celeris.Context) (int, *kw1598Round) {
	id, _ := strconv.Atoi(c.Param("id"))
	s.mu.Lock()
	defer s.mu.Unlock()
	return id, s.rounds[id]
}

var kw1598CT = [][2]string{{"content-type", "text/plain"}}

// kw1598LateWriter makes every call a kept StreamWriter can make, once fired.
func kw1598LateWriter(rd *kw1598Round, sw *celeris.StreamWriter, tag string) {
	<-rd.fire
	out := map[string]error{}
	func() {
		defer func() {
			if p := recover(); p != nil {
				out["panic"] = fmt.Errorf("%v", p)
			}
		}()
		_, out["Write"] = sw.Write([]byte(tag))
		out["Flush"] = sw.Flush()
		out["WriteHeader"] = sw.WriteHeader(200, [][2]string{{"x-late", tag}})
		out["Close"] = sw.Close()
	}()
	if rd.barrier {
		rd.ack <- struct{}{}
	}
	rd.late <- out
}

func (rd *kw1598Round) fireNow() {
	if !rd.spawn {
		return
	}
	close(rd.fire)
	if rd.barrier {
		select {
		case <-rd.ack:
		case <-time.After(5 * time.Second):
		}
		return
	}
	for s := time.Now(); time.Since(s) < rd.spin; {
	}
}

// kw1598R2 is request 2's handler, the same for the writer and the Context tests.
func kw1598R2(c *celeris.Context, rd *kw1598Round) string {
	var errs string
	if rd.moment == "M2" {
		rd.fireNow()
	}
	if rd.variant == "stream" {
		sw := c.StreamWriter()
		if sw == nil {
			return "nil StreamWriter"
		}
		if err := sw.WriteHeader(200, kw1598CT); err != nil {
			errs += "WriteHeader: " + err.Error() + "; "
		}
		if _, err := sw.Write([]byte("r2-part-A")); err != nil {
			errs += "WriteA: " + err.Error() + "; "
		}
		if rd.moment == "M3" {
			rd.fireNow()
		}
		if _, err := sw.Write([]byte("r2-part-B")); err != nil {
			errs += "WriteB: " + err.Error() + "; "
		}
		if err := sw.Close(); err != nil {
			errs += "Close: " + err.Error() + "; "
		}
		return errs
	}
	if err := c.Blob(200, "text/plain", []byte("r2-plain-body")); err != nil {
		errs += "Blob: " + err.Error() + "; "
	}
	if rd.moment == "M3" {
		rd.fireNow()
	}
	return errs
}

func kw1598Start(t *testing.T, e dw1577Engine, r1 func(*kw1598Server, *celeris.Context) error) *kw1598Server {
	srv := &kw1598Server{rounds: map[int]*kw1598Round{}}
	srv.addr = dw1577Start(t, e, celeris.HTTP1, false, func(s *celeris.Server) {
		s.GET("/r1/:id", func(c *celeris.Context) error { return r1(srv, c) })
		s.GET("/r2/:id", func(c *celeris.Context) error {
			_, rd := srv.round(c)
			errs := kw1598R2(c, rd)
			rd.r2 <- c.RemoteAddr() + "|" + errs
			return nil
		})
		s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "pong") })
	})
	return srv
}

// The writer kept: request 1 streams its response through the writer.
func kw1598R1Writer(srv *kw1598Server, c *celeris.Context) error {
	id, rd := srv.round(c)
	sw := c.StreamWriter()
	kept := sw
	if rd.second {
		sw = c.StreamWriter()
	}
	var errs string
	if err := sw.WriteHeader(200, kw1598CT); err != nil {
		errs += "WriteHeader: " + err.Error() + "; "
	}
	if _, err := sw.Write([]byte("r1-body")); err != nil {
		errs += "Write: " + err.Error() + "; "
	}
	if !rd.noClose {
		if err := sw.Close(); err != nil {
			errs += "Close: " + err.Error() + "; "
		}
	}
	if rd.spawn {
		go kw1598LateWriter(rd, kept, fmt.Sprintf("@@LATE%d@@", id))
	}
	rd.r1 <- c.RemoteAddr() + "|" + errs
	return nil // WITHOUT Detach
}

var kw1598Date = regexp.MustCompile(`(?i)\r\ndate: [^\r]*`)

// kw1598ReadResp reads one HTTP/1.1 response (content-length or chunked) and
// returns it and what was read past it.
func kw1598ReadResp(c net.Conn, buf []byte) (resp, rest []byte, err error) {
	tmp := make([]byte, 64<<10)
	more := func() error {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if n > 0 {
			return nil
		}
		return err
	}
	for {
		hend := bytes.Index(buf, []byte("\r\n\r\n"))
		if hend < 0 {
			if err := more(); err != nil {
				return buf, nil, err
			}
			continue
		}
		hend += 4
		head := strings.ToLower(string(buf[:hend]))
		if strings.Contains(head, "transfer-encoding: chunked") {
			pos := hend
			for {
				i := bytes.Index(buf[pos:], []byte("\r\n"))
				if i < 0 {
					if err := more(); err != nil {
						return buf, nil, err
					}
					continue
				}
				sz, perr := strconv.ParseInt(string(buf[pos:pos+i]), 16, 64)
				if perr != nil {
					return buf, nil, fmt.Errorf("chunk size %q", buf[pos:pos+i])
				}
				end := pos + i + 2 + int(sz) + 2
				for len(buf) < end {
					if err := more(); err != nil {
						return buf, nil, err
					}
				}
				pos = end
				if sz == 0 {
					return buf[:pos], buf[pos:], nil
				}
			}
		}
		cl := 0
		if i := strings.Index(head, "content-length: "); i >= 0 {
			cl, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(head[i+16:], "\r\n", 2)[0]))
		}
		for len(buf) < hend+cl {
			if err := more(); err != nil {
				return buf, nil, err
			}
		}
		return buf[:hend+cl], buf[hend+cl:], nil
	}
}

// kw1598ReadFor reads whatever arrives within d.
func kw1598ReadFor(c net.Conn, d time.Duration) []byte {
	var out []byte
	tmp := make([]byte, 64<<10)
	_ = c.SetReadDeadline(time.Now().Add(d))
	for {
		n, err := c.Read(tmp)
		out = append(out, tmp[:n]...)
		if err != nil {
			return out
		}
	}
}

// kw1598Run runs one round on a fresh connection: request 1, the late call at
// its moment, request 2, GET /ping. It returns the bytes of request 2 and /ping
// (Date normalised), the bytes seen in the gap, and the late call's results.
func kw1598Run(t *testing.T, srv *kw1598Server, rd *kw1598Round) (got, gap []byte, late map[string]error) {
	t.Helper()
	srv.mu.Lock()
	id := srv.next
	srv.next++
	srv.rounds[id] = rd
	srv.mu.Unlock()
	c, err := net.Dial("tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	local := c.LocalAddr().String()
	_, _ = fmt.Fprintf(c, "GET /r1/%d HTTP/1.1\r\nHost: x\r\n\r\n", id)
	_, rest, err := kw1598ReadResp(c, nil)
	if err != nil {
		t.Fatalf("round %d: response 1: %v", id, err)
	}
	r1 := <-rd.r1
	if a, e, _ := strings.Cut(r1, "|"); a != local || e != "" {
		t.Fatalf("round %d: request 1 on %s (client %s), errors %q", id, a, local, e)
	}
	waitLate := func() {
		select {
		case late = <-rd.late:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the late call did not return", id)
		}
	}
	if rd.moment == "M1" && rd.spawn {
		close(rd.fire)
		waitLate()
		gap = append(rest, kw1598ReadFor(c, 30*time.Millisecond)...)
		rest = nil
	}
	_, _ = fmt.Fprintf(c, "GET /r2/%d HTTP/1.1\r\nHost: x\r\n\r\n", id)
	var r2 string
	select {
	case r2 = <-rd.r2:
	case <-time.After(5 * time.Second):
		t.Fatalf("round %d: request 2's handler did not run", id)
	}
	if a, e, _ := strings.Cut(r2, "|"); a != local || e != "" {
		t.Errorf("round %d: request 2 on %s (client %s), errors %q", id, a, local, e)
	}
	if rd.moment != "M1" && rd.spawn {
		waitLate()
	}
	_, _ = fmt.Fprintf(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")
	buf := rest
	for !bytes.HasSuffix(buf, []byte("pong")) {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		tmp := make([]byte, 64<<10)
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
	}
	return kw1598Date.ReplaceAll(buf, []byte("\r\ndate: X")), gap, late
}

type kw1598Row struct {
	moment  string
	barrier bool
	rounds  int
	second  bool
	noClose bool
}

// The probe's rows (barrier rounds 10, race rounds 40, its counts) in both of
// its tables: request 1 closes its writer, or leaves the end to the engine
// (the probe's "not closed" table). And the second writer of one request.
var kw1598Rows = func() []kw1598Row {
	var rows []kw1598Row
	for _, noClose := range []bool{false, true} {
		rows = append(rows,
			kw1598Row{"M1", true, 10, false, noClose},
			kw1598Row{"M2", true, 10, false, noClose},
			kw1598Row{"M2", false, 40, false, noClose},
			kw1598Row{"M3", true, 10, false, noClose},
			kw1598Row{"M3", false, 40, false, noClose},
		)
	}
	return append(rows, kw1598Row{"M2", true, 10, true, false})
}()

func (r kw1598Row) name() string {
	mode := "race"
	if r.barrier {
		mode = "barrier"
	}
	if r.second {
		mode += "/second-writer"
	}
	r1 := "r1-closed"
	if r.noClose {
		r1 = "r1-not-closed"
	}
	return r1 + "/" + r.moment + "/" + mode
}

func newKw1598Round(variant string, r kw1598Row, spawn bool, i int) *kw1598Round {
	return &kw1598Round{variant: variant, moment: r.moment, barrier: r.barrier, spawn: spawn, second: r.second, noClose: r.noClose,
		spin: time.Duration(i%6) * 20 * time.Microsecond,
		fire: make(chan struct{}), ack: make(chan struct{}, 1), late: make(chan map[string]error, 1),
		r1: make(chan string, 1), r2: make(chan string, 1)}
}

func TestKeptStreamWriterIsRefusedAtTheHandlersEnd1598(t *testing.T) {
	for _, e := range kw1598Engines {
		t.Run(e.name, func(t *testing.T) {
			srv := kw1598Start(t, e, kw1598R1Writer)
			for _, variant := range []string{"stream", "plain"} {
				for _, row := range kw1598Rows {
					t.Run(variant+"/"+row.name(), func(t *testing.T) {
						var ref []byte
						for i := range 2 {
							got, _, _ := kw1598Run(t, srv, newKw1598Round(variant, row, false, i))
							if ref == nil {
								ref = got
							} else if !bytes.Equal(ref, got) {
								t.Fatalf("the reference rounds differ: %q and %q", ref, got)
							}
						}
						bad := 0
						for i := range row.rounds {
							got, gap, late := kw1598Run(t, srv, newKw1598Round(variant, row, true, i))
							for call, err := range late {
								if !errors.Is(err, stream.ErrStreamEnded) {
									t.Errorf("round %d: the late %s returned %v, want ErrStreamEnded", i, call, err)
								}
							}
							if len(gap) > 0 || !bytes.Equal(ref, got) {
								bad++
								if bad <= 3 {
									t.Errorf("round %d: gap bytes %q; request 2 and /ping got\n%q\nwant\n%q", i, gap, got, ref)
								}
							}
						}
						if bad > 0 {
							t.Errorf("%d of %d rounds were not exact", bad, row.rounds)
						}
					})
				}
			}
		})
	}
}
