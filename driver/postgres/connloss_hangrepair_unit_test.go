package postgres

// Tests of the repair's decision, of the socket-table parser and of the shadow
// plain client (celeris#1673). They print nothing when they pass. The decision
// cannot be run against a real "the driver's socket received no reset" outcome on
// this or any portable machine, so it is run on recorded data: the
// rows of the one hosted Windows hang, and variants of them that each break one
// condition. TestHangSettle runs the real watchdog, snapshot and settle code
// against a socket table the test supplies.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The rows of the hosted Windows hang (listener 52069, driver 52073).
const hangWindowsHung = "  Proto  Local Address          Foreign Address        State           PID\r\n" +
	"  TCP    127.0.0.1:52069        0.0.0.0:0              LISTENING       6432\r\n" +
	"  TCP    127.0.0.1:52073        127.0.0.1:52069        ESTABLISHED     6432\r\n"

func TestHangParseSockets(t *testing.T) {
	rows := hangParseSockets(hangWindowsHung)
	want := []hangSockRow{{"52069", "0", "LISTEN"}, {"52073", "52069", "ESTABLISHED"}}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Errorf("windows rows %v, want %v", rows, want)
	}
	darwin := "tcp4       0      0  127.0.0.1.52073        127.0.0.1.52069        ESTABLISHED\n" +
		"tcp4       0      0  127.0.0.1.52069        *.*                    LISTEN\n"
	if r := hangParseSockets(darwin); len(r) != 2 || r[0].localPort != "52073" || r[0].foreignPort != "52069" || r[1].state != "LISTEN" {
		t.Errorf("darwin rows %v", r)
	}
	ss := "State   Recv-Q  Send-Q   Local Address:Port    Peer Address:Port\n" +
		"LISTEN  0       128      127.0.0.1:52069       0.0.0.0:*\n" +
		"ESTAB   0       0        127.0.0.1:52073       127.0.0.1:52069\n" +
		"TIME-WAIT 0     0        127.0.0.1:52074       127.0.0.1:52069\n"
	r := hangParseSockets(ss)
	if len(r) != 3 || r[1].state != "ESTABLISHED" || r[2].state != "TIME_WAIT" || r[0].foreignPort != "*" {
		t.Errorf("ss rows %v", r)
	}
	if r := hangParseSockets("Proto/ID Flags Local Address Foreign Address (state)\n"); len(r) != 0 {
		t.Errorf("header only: %v", r)
	}
}

// hangSockTable builds a Windows-format table: the listener, the driver's row
// (port driver, state drvState; none when driver is ""), and the fake server's
// side of it (state srvState; none when empty).
func hangSockTable(listen, driver, drvState, srvState string) string {
	t := "  Proto  Local Address          Foreign Address        State           PID\r\n" +
		"  TCP    127.0.0.1:" + listen + "        0.0.0.0:0              LISTENING       6432\r\n"
	if driver != "" {
		t += "  TCP    127.0.0.1:" + driver + "        127.0.0.1:" + listen + "        " + drvState + "     6432\r\n"
		if srvState != "" {
			t += "  TCP    127.0.0.1:" + listen + "        127.0.0.1:" + driver + "        " + srvState + "     6432\r\n"
		}
	}
	return t
}

// TestHangSettle runs one hang end to end without a driver: the watchdog fires
// while the "call" is still running, the call returns the context's error, and
// settle decides on the watchdog's snapshot from the server events the test
// logged and the socket table it supplies. Only the pass cases are a call that
// ended by its context on a socket that had received no reset; every other case
// is a failure.
func TestHangSettle(t *testing.T) {
	const listen, port = "52069", "52073"
	type events struct {
		accepts       []string // peer ports, one accept event each
		linger, close bool
	}
	pass := events{accepts: []string{port}, linger: true, close: true}
	for _, c := range []struct {
		name     string
		ev       events
		table    string
		tableErr error
		rst      bool
		returnAt time.Duration // 0: the call is still running at the watchdog
		want     bool
		reason   string // a part of the reason when it is refused
	}{
		{"socket ESTABLISHED, same connection, server closed", pass, hangSockTable(listen, port, "ESTABLISHED", ""), nil, true, 0, true, ""},
		{"server never closed (forced hang: no reply, no close)", events{accepts: []string{port}}, hangSockTable(listen, port, "ESTABLISHED", "ESTABLISHED"), nil, true, 0, false, "had not set linger 0 and closed"},
		{"server set linger but Close not logged", events{accepts: []string{port}, linger: true}, hangSockTable(listen, port, "ESTABLISHED", ""), nil, true, 0, false, "Close done: false"},
		{"driver row gone", pass, hangSockTable(listen, "", "", ""), nil, true, 0, false, "row is gone"},
		{"another connection (port mismatch)", events{accepts: []string{"52999"}, linger: true, close: true}, hangSockTable(listen, port, "ESTABLISHED", ""), nil, true, 0, false, "same connection: no"},
		{"driver socket CLOSE_WAIT", pass, hangSockTable(listen, port, "CLOSE_WAIT", ""), nil, true, 0, false, "not ESTABLISHED"},
		{"server side still ESTABLISHED", pass, hangSockTable(listen, port, "ESTABLISHED", "ESTABLISHED"), nil, true, 0, false, "still ESTABLISHED"},
		{"two connections accepted", events{accepts: []string{port, "52080"}, linger: true, close: true}, hangSockTable(listen, port, "ESTABLISHED", ""), nil, true, 0, false, "accepted 2 connections"},
		{"table not readable", pass, "", errors.New("netstat failed"), true, 0, false, "was not read"},
		{"table without rows", pass, "garbage\n", nil, true, 0, false, "no loopback TCP row"},
		{"cell closes without a reset (rst=false)", pass, hangSockTable(listen, port, "ESTABLISHED", ""), nil, false, 0, false, ""},
		{"call returned before the watchdog", pass, hangSockTable(listen, port, "ESTABLISHED", ""), nil, true, 5 * time.Millisecond, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newHangWatch("unit", 7)
			w.rst = c.rst
			w.readSockets = func() (string, error) { return c.table, c.tableErr }
			for _, p := range c.ev.accepts {
				w.log.add(w.log.nextConn(), "accept", 0, 0, nil, "127.0.0.1:"+p)
			}
			if c.ev.linger {
				w.log.add(1, "SetLinger(0)", 0, 0, nil, "")
			}
			if c.ev.close {
				w.log.add(1, "Close", 0, 0, nil, "")
			}
			w.arm(hangLead+40*time.Millisecond, "127.0.0.1:"+listen, nil)
			wait := 120 * time.Millisecond // past the watchdog at 40 ms
			if c.returnAt > 0 {
				wait = c.returnAt
			}
			time.Sleep(wait)
			w.returned(context.DeadlineExceeded)
			o := w.settle(context.DeadlineExceeded, true)
			if o.repaired != c.want {
				t.Fatalf("repaired = %v (%s), want %v", o.repaired, w.why, c.want)
			}
			if !c.want && c.reason != "" && !strings.Contains(w.why, c.reason) {
				t.Errorf("reason %q does not contain %q", w.why, c.reason)
			}
			if c.want && w.mid.sameConn != "yes" || c.want && w.mid.driverPort != port {
				t.Errorf("snapshot: same connection %q, driver port %q", w.mid.sameConn, w.mid.driverPort)
			}
			// the block of a refused hang names the reason and the connection
			if !c.want && o.fired {
				out := w.render(context.DeadlineExceeded, o.fired, o.ret, o.late)
				for _, s := range []string{"HANGDUMP unit iter 7", "driver socket:", "same connection:"} {
					if !strings.Contains(out, s) {
						t.Errorf("%q missing from the block:\n%s", s, out)
					}
				}
			}
		})
	}
}

// TestShadowSeesTheReset: a plain client of the fake server that closes with a
// reset reads the reset at once; nothing is missed.
func TestShadowSeesTheReset(t *testing.T) {
	cfg := arCfg{end: arCCPart, n: 50, rst: true, delay: 400 * time.Microsecond}
	r := startArShadow(t, cfg, false, arShadowWait).result()
	// The bytes read before the reset are not asserted: a reset discards what the
	// client has not read yet, so the count is 0 or any number (Windows, #1675).
	if r.setupErr != nil || r.missed || r.err == nil {
		t.Fatalf("the plain client: %v", r)
	}
}

// TestShadowCountsAMiss: with the plain client's server hung by its knob, the
// read ends by its deadline, the miss is counted, and the summary line says so.
func TestShadowCountsAMiss(t *testing.T) {
	arForceShadowHang.Store(1)
	defer arForceShadowHang.Store(0)
	cfg := arCfg{end: arCCPart, n: 50, rst: true}
	r := startArShadow(t, cfg, false, 150*time.Millisecond).result()
	if !r.missed || r.setupErr != nil {
		t.Fatalf("the plain client did not miss: %v", r)
	}
	var st arShadowStats
	if st.summary() != "" {
		t.Fatal("a summary with nothing counted")
	}
	st.note("cell", 2, r)
	st.repairs.Add(1)
	if s := st.summary(); !strings.Contains(s, "1 of 1 resets missed") || !strings.Contains(s, "cell iter 2") || !strings.Contains(s, "repair: 1") {
		t.Errorf("summary %q", s)
	}
}

// realEv is one event of a hosted block, with its time in ms since the iteration began.
type realEv struct {
	ms   float64
	conn int
	what string
	n, m int
	note string
	err  error
}

func feedReal(l *hangLog, evs []realEv) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range evs {
		l.ev = append(l.ev, hangEvent{at: l.start.Add(time.Duration(e.ms * float64(time.Millisecond))), conn: e.conn, what: e.what, n: e.n, m: e.m, err: e.err, note: e.note})
	}
	l.conns.Store(int32(len(evs)))
}

// TestHangSettleHostedHangs runs the two hangs the hosted run 48370852919 caught
// (job 1 repetition 2, job 3 repetition 6; Windows, GOMAXPROCS 4): their socket
// rows, with the one stale TIME_WAIT row to the fake server's port beside the
// driver's ESTABLISHED row, and their server events as the log held them at the
// watchdog's snapshot. The events that came after the snapshot (the cancel
// exchange) are fed after it, as they happened. Both must be repaired.
func TestHangSettleHostedHangs(t *testing.T) {
	hdr := "  Proto  Local Address          Foreign Address        State           PID\r\n"
	for _, c := range []struct {
		name, listen, port, table string
		before, after             []realEv
		closedAt                  string
	}{
		{
			name: "job1-rep2 poolDirect/queryRow/ext=true/rst=true/ccPartial iter 3", listen: "56555", port: "56557",
			table: hdr +
				"  TCP    127.0.0.1:49270        127.0.0.1:56555        TIME_WAIT       0\r\n" +
				"  TCP    127.0.0.1:56555        0.0.0.0:0              LISTENING       7980\r\n" +
				"  TCP    127.0.0.1:56557        127.0.0.1:56555        ESTABLISHED     7980\r\n",
			before: []realEv{
				{0, 0, "call begin", 0, 0, "goroutine 6741", nil}, {0.727, 1, "accept", 0, 0, "127.0.0.1:56557", nil},
				{0.727, 1, "readMsg", 80, 66, "P", nil}, {0.727, 1, "readMsg", 68, 36, "D", nil}, {0.727, 1, "readMsg", 83, 0, "S", nil},
				{1.178, 1, "readMsg", 66, 51, "B", nil}, {1.178, 1, "readMsg", 69, 5, "E", nil}, {1.178, 1, "readMsg", 83, 0, "S", nil},
				{1.178, 1, "reply delay", 1200, 0, "us", nil}, {2.741, 1, "Write reply", 31, 31, "ccPartial", nil},
				{2.741, 1, "SetLinger(0)", 0, 0, "", nil}, {2.741, 1, "Close", 0, 0, "", nil}, {2.741, 1, "handler ended", 0, 0, "", nil},
			},
			after: []realEv{
				{5001.889, 2, "accept", 0, 0, "127.0.0.1:56911", nil}, {6007.954, 2, "readMsg", 0, 0, "", errors.New("EOF")}, {6007.954, 2, "handler ended", 0, 0, "", nil},
			},
			closedAt: "closed at +2.741 ms",
		},
		{
			name: "job3-rep6 poolDirect/query/ext=true/rst=true/ccPartial iter 4", listen: "49369", port: "49378",
			table: hdr +
				"  TCP    127.0.0.1:49369        0.0.0.0:0              LISTENING       9816\r\n" +
				"  TCP    127.0.0.1:49378        127.0.0.1:49369        ESTABLISHED     9816\r\n" +
				"  TCP    127.0.0.1:57500        127.0.0.1:49369        TIME_WAIT       0\r\n",
			before: []realEv{
				{0, 0, "call begin", 0, 0, "goroutine 6687", nil}, {0.569, 1, "accept", 0, 0, "127.0.0.1:49378", nil},
				{0.569, 1, "readMsg", 80, 66, "P", nil}, {0.569, 1, "readMsg", 68, 36, "D", nil}, {0.569, 1, "readMsg", 83, 0, "S", nil},
				{0.569, 1, "readMsg", 66, 51, "B", nil}, {0.569, 1, "readMsg", 69, 5, "E", nil}, {0.569, 1, "readMsg", 83, 0, "S", nil},
				{0.569, 1, "reply delay", 1600, 0, "us", nil}, {2.712, 1, "Write reply", 962, 962, "ccPartial", nil},
				{2.712, 1, "SetLinger(0)", 0, 0, "", nil}, {2.712, 1, "Close", 0, 0, "", nil}, {2.712, 1, "handler ended", 0, 0, "", nil},
			},
			after: []realEv{
				{5002.095, 2, "accept", 0, 0, "127.0.0.1:53489", nil}, {6001.000, 2, "readMsg", 0, 0, "", errors.New("EOF")}, {6001.000, 2, "handler ended", 0, 0, "", nil},
			},
			closedAt: "closed at +2.712 ms",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newHangWatch(c.name, 3)
			w.rst = true
			w.readSockets = func() (string, error) { return c.table, nil }
			feedReal(w.log, c.before)
			w.arm(hangLead+40*time.Millisecond, "127.0.0.1:"+c.listen, nil)
			time.Sleep(120 * time.Millisecond)
			<-w.done
			feedReal(w.log, c.after)
			w.returned(context.DeadlineExceeded)
			o := w.settle(context.DeadlineExceeded, true)
			if !o.repaired {
				t.Fatalf("not repaired: %s", w.why)
			}
			if w.mid.driverPort != c.port || w.mid.sameConn != "yes" || w.mid.driverRows != 1 {
				t.Errorf("driver port %q rows %d same connection %q", w.mid.driverPort, w.mid.driverRows, w.mid.sameConn)
			}
			line := w.repairLine()
			for _, s := range []string{"the driver's socket received no reset", "ESTABLISHED in the OS table at +", c.closedAt, "the call ended by its context"} {
				if !strings.Contains(line, s) {
					t.Errorf("%q missing from %q", s, line)
				}
			}
			if strings.Contains(line, "by the OS") || strings.Contains(line, "not delivered") {
				t.Errorf("the line claims more than the snapshot showed: %q", line)
			}
			if v := w.shadowVerdict(); !strings.HasPrefix(v, "shadow plain client for the same iteration:") {
				t.Errorf("verdict %q", v)
			}
		})
	}
}

// A stale TIME_WAIT or CLOSED row does not count; a live one of another state does.
func TestHangDeriveStaleRows(t *testing.T) {
	const l = "52069"
	for _, c := range []struct {
		name  string
		extra string // the state of a second row, from another port, to the same listener
		rows  int
	}{
		{"TIME_WAIT is ignored", "TIME_WAIT", 1}, {"CLOSED is ignored", "CLOSED", 1},
		{"CLOSE_WAIT counts", "CLOSE_WAIT", 2}, {"FIN_WAIT_2 counts", "FIN_WAIT_2", 2}, {"LAST_ACK counts", "LAST_ACK", 2},
		{"CLOSING counts", "CLOSING", 2}, {"FIN_WAIT_1 counts", "FIN_WAIT_1", 2}, {"ESTABLISHED counts", "ESTABLISHED", 2},
	} {
		s := hangSnap{rows: hangParseSockets(hangSockTable(l, "52073", "ESTABLISHED", "") +
			"  TCP    127.0.0.1:40000        127.0.0.1:" + l + "        " + c.extra + "     0\r\n")}
		s.derive("127.0.0.1:" + l)
		if s.driverRows != c.rows {
			t.Errorf("%s: %d rows connected to the fake server, want %d", c.name, s.driverRows, c.rows)
		}
	}
}

func TestHangAnnotationAndBlocksFile(t *testing.T) {
	a := hangAnnotation("cell iter 3: 100% of it\nsecond line")
	if !strings.HasPrefix(a, "::warning title=connloss hang repaired::cell iter 3: 100%25 of it%0Asecond line") || strings.ContainsAny(a, "\r\n") {
		t.Errorf("annotation %q", a)
	}
	f := filepath.Join(t.TempDir(), "blocks.txt")
	t.Setenv("CELERIS_CONNLOSS_BLOCKS", f)
	hangAppendBlock("cell", 1, "block one")
	hangAppendBlock("cell", 2, "block two")
	b, err := os.ReadFile(f)
	if err != nil || strings.Count(string(b), "====") != 2 || !strings.Contains(string(b), "block two") {
		t.Errorf("blocks file %q, %v", b, err)
	}
	t.Setenv("CELERIS_CONNLOSS_BLOCKS", "")
	hangAppendBlock("cell", 3, "not written") // no variable: nothing happens
	if b2, _ := os.ReadFile(f); strings.Contains(string(b2), "not written") {
		t.Error("a block was written with the variable unset")
	}
}
