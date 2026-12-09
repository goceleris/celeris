package postgres

// Tests of the repair's decision, of the socket-table parser and of the shadow
// plain client (celeris#1673). They print nothing when they pass. The decision
// cannot be run against a real "the operating system did not deliver the reset"
// outcome on this or any portable machine, so it is run on recorded data: the
// rows of the one hosted Windows hang, and variants of them that each break one
// condition. TestHangSettle runs the real watchdog, snapshot and settle code
// against a socket table the test supplies.

import (
	"context"
	"errors"
	"fmt"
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
// logged and the socket table it supplies. Only the pass case is the reset the
// operating system did not deliver; every other case is a failure.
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
		{"delivered-not: row ESTABLISHED, same connection, server closed", pass, hangSockTable(listen, port, "ESTABLISHED", ""), nil, true, 0, true, ""},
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
				out := w.render(context.DeadlineExceeded, o.fired, o.ret)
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
	if r.setupErr != nil || r.missed || r.err == nil || r.n == 0 {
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
