package postgres

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// This file is a fake PostgreSQL backend that serves the extended protocol for
// queries with columns, records the result-format codes of every Bind, and
// answers each column in the format the Bind asked for. It uses only the wire
// protocol and names nothing of the result-format change, so the same file
// builds on a tree without it (the allocation comparison runs against main).

// fakeCol is one column of a fake query: its type and the cell's text and
// binary forms.
type fakeCol struct {
	name string
	oid  uint32
	text []byte
	bin  []byte
}

// fakeBind is one Bind the server saw.
type fakeBind struct {
	stmt  string
	codes []int16
}

// A query whose colsFor result is nil returns no row description (NoData), one
// whose result is empty but not nil returns a row description of zero columns.
//
// fakeFormatServer is the state of the backend: the columns each query
// returns (colsFor, read under the lock, so a test can change them between
// calls to model a schema change) and the Binds seen so far.
type fakeFormatServer struct {
	mu       sync.Mutex
	colsFor  func(query string) []fakeCol
	binds    []fakeBind
	loseNext map[string][]string // statement name -> SQLSTATEs its next Binds get, in order
	loseAny  string              // SQLSTATE the next Bind of any statement gets
	stuck    map[string]string   // statement name -> SQLSTATE of every Bind of it, once loseAny hit it
	parses   int
}

func newFakeFormatServer(colsFor func(query string) []fakeCol) *fakeFormatServer {
	return &fakeFormatServer{colsFor: colsFor, loseNext: map[string][]string{}}
}

func (s *fakeFormatServer) setCols(colsFor func(query string) []fakeCol) {
	s.mu.Lock()
	s.colsFor = colsFor
	s.mu.Unlock()
}

func (s *fakeFormatServer) lose(stmt string) { s.failNext(stmt, "26000") }

// failNext makes the next Bind of stmt fail with the SQLSTATE code (after the
// Binds already queued for it).
func (s *fakeFormatServer) failNext(stmt, code string) {
	s.mu.Lock()
	s.loseNext[stmt] = append(s.loseNext[stmt], code)
	s.mu.Unlock()
}

// failNextAny makes the next Bind of any statement fail with the SQLSTATE
// code, and every later Bind of that statement too, as a server does for a
// statement whose plan changed: the name of a statement the driver has not
// prepared yet is not known to the test, so a cold-cache call cannot be aimed
// by name.
func (s *fakeFormatServer) failNextAny(code string) {
	s.mu.Lock()
	s.loseAny = code
	s.mu.Unlock()
}

// failAlways makes every Bind of stmt fail with the SQLSTATE code, as a server
// does for a statement whose plan changed.
func (s *fakeFormatServer) failAlways(stmt, code string) {
	s.mu.Lock()
	if s.stuck == nil {
		s.stuck = map[string]string{}
	}
	s.stuck[stmt] = code
	s.mu.Unlock()
}

func (s *fakeFormatServer) bindLog() []fakeBind {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeBind(nil), s.binds...)
}

func (s *fakeFormatServer) lastBind(t testing.TB) fakeBind {
	t.Helper()
	b := s.bindLog()
	if len(b) == 0 {
		t.Fatal("the server saw no Bind")
	}
	return b[len(b)-1]
}

func (s *fakeFormatServer) parseCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parses
}

func fakeFormatMsg(buf []byte, typ byte, payload []byte) []byte {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(4+len(payload)))
	buf = append(buf, hdr[:]...)
	return append(buf, payload...)
}

// fakeCode is the format of column i under a Bind result-code vector: no
// codes mean text, one code applies to all columns, else one code each.
func fakeCode(codes []int16, i int) int16 {
	switch {
	case len(codes) == 0:
		return 0
	case len(codes) == 1:
		return codes[0]
	default:
		return codes[i]
	}
}

func fakeRowDesc(cols []fakeCol, codes []int16) []byte {
	out := binary.BigEndian.AppendUint16(nil, uint16(len(cols)))
	for i, c := range cols {
		out = append(out, c.name...)
		out = append(out, 0)
		out = binary.BigEndian.AppendUint32(out, 0)
		out = binary.BigEndian.AppendUint16(out, 0)
		out = binary.BigEndian.AppendUint32(out, c.oid)
		out = binary.BigEndian.AppendUint16(out, 0xFFFF)
		out = binary.BigEndian.AppendUint32(out, 0xFFFFFFFF)
		out = binary.BigEndian.AppendUint16(out, uint16(fakeCode(codes, i)))
	}
	return out
}

func fakeDataRow(cols []fakeCol, codes []int16) []byte {
	out := binary.BigEndian.AppendUint16(nil, uint16(len(cols)))
	for i, c := range cols {
		cell := c.text
		if fakeCode(codes, i) == 1 {
			cell = c.bin
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(cell)))
		out = append(out, cell...)
	}
	return out
}

// bindResultCodes parses the statement name and the result-format codes out of
// a Bind payload (portal, statement, parameter format codes, parameters, result
// codes).
func bindResultCodes(p []byte) (stmt string, codes []int16) {
	i := bytes.IndexByte(p, 0)
	p = p[i+1:]
	i = bytes.IndexByte(p, 0)
	stmt = string(p[:i])
	p = p[i+1:]
	nf := int(binary.BigEndian.Uint16(p))
	p = p[2+2*nf:]
	np := int(binary.BigEndian.Uint16(p))
	p = p[2:]
	for j := 0; j < np; j++ {
		n := int32(binary.BigEndian.Uint32(p))
		p = p[4:]
		if n > 0 {
			p = p[n:]
		}
	}
	nr := int(binary.BigEndian.Uint16(p))
	p = p[2:]
	for j := 0; j < nr; j++ {
		codes = append(codes, int16(binary.BigEndian.Uint16(p)))
		p = p[2:]
	}
	return stmt, codes
}

// serve runs the backend on an accepted connection after the startup. Every
// reply up to a Sync is written in one piece.
func (s *fakeFormatServer) serve(c net.Conn) {
	stmts := map[string]string{} // statement name -> query
	var buf []byte
	var curStmt string
	var curCodes []int16
	errored := false
	cols := func(stmt string) []fakeCol {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.colsFor(stmts[stmt])
	}
	for {
		typ, p, err := readMsg(c)
		if err != nil {
			return
		}
		switch typ {
		case protocol.MsgTerminate:
			return
		case protocol.MsgParse:
			i := bytes.IndexByte(p, 0)
			name := string(p[:i])
			rest := p[i+1:]
			j := bytes.IndexByte(rest, 0)
			stmts[name] = string(rest[:j])
			s.mu.Lock()
			s.parses++
			s.mu.Unlock()
			buf = fakeFormatMsg(buf, protocol.BackendParseComplete, nil)
		case protocol.MsgDescribe:
			if errored {
				continue
			}
			if p[0] == 'S' {
				buf = fakeFormatMsg(buf, protocol.BackendParameterDesc, buildParameterDescription([]uint32{protocol.OIDInt4}))
				if cs := cols(string(p[1 : len(p)-1])); cs == nil {
					buf = fakeFormatMsg(buf, protocol.BackendNoData, nil)
				} else {
					buf = fakeFormatMsg(buf, protocol.BackendRowDescription, fakeRowDesc(cs, []int16{0}))
				}
				continue
			}
			if cs := cols(curStmt); cs == nil {
				buf = fakeFormatMsg(buf, protocol.BackendNoData, nil)
			} else {
				buf = fakeFormatMsg(buf, protocol.BackendRowDescription, fakeRowDesc(cs, curCodes))
			}
		case protocol.MsgBind:
			stmt, codes := bindResultCodes(p)
			s.mu.Lock()
			s.binds = append(s.binds, fakeBind{stmt: stmt, codes: codes})
			var code string
			lost := len(s.loseNext[stmt]) > 0
			if lost {
				code = s.loseNext[stmt][0]
				s.loseNext[stmt] = s.loseNext[stmt][1:]
			}
			if c, ok := s.stuck[stmt]; ok && !lost {
				code, lost = c, true
			}
			if _, known := stmts[stmt]; !lost && stmt != "" && !known {
				// A statement the connection never prepared or has closed.
				code, lost = "26000", true
			}
			if !lost && s.loseAny != "" {
				code, lost, s.loseAny = s.loseAny, true, ""
				if s.stuck == nil {
					s.stuck = map[string]string{}
				}
				s.stuck[stmt] = code
			}
			s.mu.Unlock()
			if lost {
				errored = true
				var e []byte
				e = append(e, 'S')
				e = append(e, "ERROR\x00"...)
				e = append(e, 'C')
				e = append(e, code+"\x00"...)
				e = append(e, 'M')
				e = append(e, "error\x00"...)
				e = append(e, 0)
				buf = fakeFormatMsg(buf, protocol.BackendErrorResponse, e)
				continue
			}
			curStmt, curCodes = stmt, codes
			buf = fakeFormatMsg(buf, protocol.BackendBindComplete, nil)
		case protocol.MsgExecute:
			if errored {
				continue
			}
			tag := "INSERT 0 1"
			if cs := cols(curStmt); cs != nil {
				buf = fakeFormatMsg(buf, protocol.BackendDataRow, fakeDataRow(cs, curCodes))
				tag = "SELECT 1"
			}
			buf = fakeFormatMsg(buf, protocol.BackendCommandComplete, append([]byte(tag), 0))
		case protocol.MsgSync:
			errored = false
			buf = fakeFormatMsg(buf, protocol.BackendReadyForQuery, []byte{'I'})
			_, _ = c.Write(buf)
			buf = buf[:0]
		case protocol.MsgQuery:
			buf = fakeFormatMsg(buf, protocol.BackendCommandComplete, append([]byte("SELECT 0"), 0))
			buf = fakeFormatMsg(buf, protocol.BackendReadyForQuery, []byte{'I'})
			_, _ = c.Write(buf)
			buf = buf[:0]
		case protocol.MsgClose:
			if p[0] == 'S' {
				delete(stmts, string(p[1:len(p)-1]))
			}
			buf = fakeFormatMsg(buf, protocol.BackendCloseComplete, nil)
		}
	}
}

// startFakeFormatPG starts the backend and returns its host and port.
func startFakeFormatPG(tb testing.TB, s *fakeFormatServer) (host, port string) {
	addr := startFakePGBench(tb, func(c net.Conn) {
		fakePGTrustStartupB(tb, c, 1, 2, s.serve)
	})
	host, port, _ = net.SplitHostPort(addr)
	return host, port
}

const (
	oidInet     uint32 = 869
	oidPoint    uint32 = 600
	oidMoney    uint32 = 790
	oidNumArr   uint32 = 1231
	oidEnumUser uint32 = 90001 // an OID outside the registry and the list: a user-defined type
)

func cellInt4() fakeCol {
	return fakeCol{name: "n", oid: protocol.OIDInt4, text: []byte("7"), bin: []byte{0, 0, 0, 7}}
}

func cellText() fakeCol {
	return fakeCol{name: "t", oid: protocol.OIDText, text: []byte("x"), bin: []byte("x")}
}

func cellPoint() fakeCol {
	return fakeCol{name: "i", oid: oidPoint, text: []byte("(1,2)"), bin: []byte{0x3f, 0xf0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0, 0, 0, 0, 0}}
}

// cellInet is a column of a type with a binary-to-text decoder in the driver.
func cellInet() fakeCol {
	return fakeCol{name: "n", oid: oidInet, text: []byte("192.168.1.5/24"), bin: []byte{2, 24, 0, 4, 192, 168, 1, 5}}
}

func cellMoney() fakeCol {
	return fakeCol{name: "d", oid: oidMoney, text: []byte("$1.00"), bin: []byte{0, 0, 0, 0, 0, 0, 0, 100}}
}

func cellNumArr() fakeCol {
	return fakeCol{name: "a", oid: oidNumArr, text: []byte("{1.5,2}"), bin: []byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 6, 164}}
}

func cellEnum() fakeCol {
	return fakeCol{name: "e", oid: oidEnumUser, text: []byte("happy"), bin: []byte("happy")}
}
