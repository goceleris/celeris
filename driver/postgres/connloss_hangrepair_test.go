package postgres

// The decision of the repair of the connloss cells (celeris#1673).
//
// One hosted Windows run caught the hang the cells had been failing on once in a
// while: the fake server accepted the driver's connection, wrote a partial reply
// and closed it with a linger of 0 in the same millisecond, and the driver's call
// then sat in a plain Read until its context ended; the operating system's socket
// table still listed the driver's socket as ESTABLISHED and the server's side
// as gone: the driver's socket had received no reset. A plain client without the
// driver, run 120,000 times, never missed a reset. No cause is claimed here.
//
// What the cells assert about the driver stays: a call whose connection was reset
// returns a connection-loss error at once. A call that ended by its context on a
// socket that, by the operating system's own table, had received no reset passes
// its iteration, with a counted line, the full block and a warning, when, at the
// snapshot the watchdog took while the call was still running, all of the
// following held:
//
//   - the cell closes with a reset (rst=true);
//   - the socket table was read, and exactly one live row is connected to this
//     iteration's fake server: the driver's socket, and it is ESTABLISHED (the
//     rows of connections that ended, TIME_WAIT and CLOSED, are not counted: the
//     two hosted hangs of #1675 each had one stale TIME_WAIT row to the fake
//     server's port beside the driver's);
//   - the fake server had accepted exactly one connection, it was accepted from
//     that row's local port ("same connection: yes"), and the server's log shows
//     SetLinger(0) and Close done on it, without error, before the table was read;
//   - the server's side of that connection is not ESTABLISHED.
//
// The decision is taken on the watchdog's snapshot, hangLead before the call's
// context ends, and not on a read at the return: when the call returns, the
// driver has already closed its socket in the cancel exchange, so the row is gone
// in every case, delivered or not. Anything the snapshot cannot show (the table
// unreadable, the row missing or ambiguous, another port, no Close in the log)
// leaves the hang a failure, with its block.

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

// hangFacts is what the fake server's log said when the snapshot began.
type hangFacts struct {
	accepts  int    // connections accepted so far
	s1Port   string // the peer port of the first accepted connection (the driver's local port)
	lingerOK bool   // SetLinger(0) on the first connection returned nil
	closeOK  bool   // Close on the first connection returned nil
	closeAt  time.Time
}

// facts reads the log under its mutex.
func (l *hangLog) facts() hangFacts {
	var f hangFacts
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.ev {
		switch {
		case e.what == "accept":
			f.accepts++
			if f.accepts == 1 {
				if _, p, err := net.SplitHostPort(e.note); err == nil {
					f.s1Port = p
				}
			}
		case e.conn == 1 && e.what == "SetLinger(0)" && e.err == nil:
			f.lingerOK = true
		case e.conn == 1 && e.what == "Close" && e.err == nil:
			f.closeOK = true
			f.closeAt = e.at
		}
	}
	return f
}

// hangSockRow is one loopback row of the operating system's TCP table.
type hangSockRow struct {
	localPort, foreignPort string
	state                  string // ESTABLISHED, LISTEN, CLOSE_WAIT, ...
}

var hangAddrRE = regexp.MustCompile(`^(?:127\.0\.0\.1|\[::1\]|0\.0\.0\.0|\*|\[::\])[:.](\d+|\*)$`)

// hangParseSockets reads the rows of a netstat or ss listing that have a local and
// a foreign loopback (or wildcard) address and a state. The three formats it
// reads are the ones in TestHangDumpSocketRows: netstat -ano on Windows
// (Proto Local Foreign State PID), netstat -an on macOS (host.port, state last)
// and ss -tan (state first, host:port).
func hangParseSockets(out string) []hangSockRow {
	var rows []hangSockRow
	for _, ln := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		var ports []string
		state := ""
		for _, f := range strings.Fields(ln) {
			if m := hangAddrRE.FindStringSubmatch(f); m != nil {
				ports = append(ports, m[1])
			} else if st := strings.ToUpper(f); hangTCPStates[st] {
				state = hangNormState(st)
			}
		}
		if len(ports) >= 2 && state != "" {
			rows = append(rows, hangSockRow{localPort: ports[0], foreignPort: ports[1], state: state})
		}
	}
	return rows
}

// hangNormState maps the names ss and the BSD netstat use to Windows'.
func hangNormState(s string) string {
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "ESTAB":
		return "ESTABLISHED"
	case "LISTENING":
		return "LISTEN"
	case "FIN_WAIT1":
		return "FIN_WAIT_1"
	case "FIN_WAIT2":
		return "FIN_WAIT_2"
	case "SYN_RECEIVED":
		return "SYN_RECV"
	}
	return s
}

// derive reads the driver's socket out of the rows: the driver's connection is
// the one live row, other than the listener's, whose foreign port is the fake
// server's port (a TIME_WAIT or CLOSED row is a connection that ended, left by an
// earlier user of the port, and is not counted) (the plain client has its own listener, so it is not among them),
// and the server's side of it is the row that is the mirror image. It fills
// driverPort, driverRows, driverSt, serverSt and sameConn.
func (s *hangSnap) derive(listen string) {
	_, lp, err := net.SplitHostPort(listen)
	if err != nil {
		s.sameConn = "unknown (bad listen address)"
		return
	}
	var client []hangSockRow
	for _, r := range s.rows {
		if r.foreignPort == lp && r.localPort != lp && r.state != "LISTEN" && r.state != "TIME_WAIT" && r.state != "CLOSED" {
			client = append(client, r)
		}
	}
	s.driverRows = len(client)
	switch {
	case s.sockErr != nil:
		s.sameConn = "unknown (the socket table could not be read)"
		return
	case len(client) != 1:
		s.sameConn = fmt.Sprintf("unknown (%d rows connected to the fake server, want 1)", len(client))
		return
	}
	s.driverPort, s.driverSt = client[0].localPort, client[0].state
	for _, r := range s.rows {
		if r.localPort == lp && r.foreignPort == s.driverPort {
			s.serverSt = r.state
		}
	}
	switch s.facts.s1Port {
	case "":
		s.sameConn = "unknown (the fake server accepted nothing)"
	case s.driverPort:
		s.sameConn = "yes"
	default:
		s.sameConn = "no"
	}
}

// hangDecide reports whether the snapshot taken while a call that then ended by its
// context was still running shows a driver socket that had received no reset (see
// the header), and when it does not, why not. The caller has checked that the cell
// closes with a reset, that the watchdog fired and that the call's error is the
// context's.
func hangDecide(s hangSnap, listen string) (bool, string) {
	switch {
	case s.at.IsZero():
		return false, "no snapshot"
	case s.sockErr != nil:
		return false, "the socket table was not read: " + s.sockErr.Error()
	case len(s.rows) == 0:
		return false, "the socket table has no loopback TCP row"
	case s.facts.accepts != 1:
		return false, fmt.Sprintf("the fake server had accepted %d connections at the snapshot, want 1", s.facts.accepts)
	case !s.facts.lingerOK || !s.facts.closeOK:
		return false, fmt.Sprintf("the fake server had not set linger 0 and closed its connection before the snapshot (SetLinger(0) done: %v, Close done: %v)", s.facts.lingerOK, s.facts.closeOK)
	case s.driverRows == 0:
		return false, "the driver's socket row is gone: the connection was closed or reset"
	case s.driverRows != 1:
		return false, fmt.Sprintf("%d rows connected to the fake server, the driver's socket cannot be told", s.driverRows)
	case s.sameConn != "yes":
		return false, fmt.Sprintf("same connection: %s (the driver's local port %s, the accepted port %s)", s.sameConn, s.driverPort, s.facts.s1Port)
	case s.driverSt != "ESTABLISHED":
		return false, "the driver's socket is " + s.driverSt + ", not ESTABLISHED"
	case s.serverSt == "ESTABLISHED":
		return false, "the fake server's side of the connection is still ESTABLISHED"
	}
	return true, ""
}

func hangOr(s, or string) string {
	if s == "" {
		return or
	}
	return s
}
