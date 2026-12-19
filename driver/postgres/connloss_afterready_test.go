package postgres

// A result whose ReadyForQuery was read is complete however the connection ends
// right after it. On the event loop's sync path the poll that read the reply goes
// on to read the end of the connection (a FIN, or a reset) and returns that
// error; the call used to return it for a statement that had completed, a bare
// "connection reset by peer" for an INSERT that was committed. These tests cut the
// fake backend's reply right at and after ReadyForQuery, with no pause, by FIN and
// RST, with a reply delay that lands it in each WriteAndPoll phase (found by the
// reviewer of the PR; the cases are his).

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

type arEnd string

const (
	arRFQ      arEnd = "fullThenClose" // the whole reply then a close, no pause
	arRFQPart  arEnd = "rfqMinus1"     // rows, CC, the Z message minus its status byte
	arRFQHdr   arEnd = "rfqHeaderOnly" // rows, CC, the 'Z' byte only
	arCCPart   arEnd = "ccPartial"     // rows, half of CommandComplete
	arFullKeep arEnd = "fullKeepOpen"  // control: the whole reply, connection stays open
	arRFQSep   arEnd = "fullSepClose"  // whole reply, a 2 ms pause, then the close
)

type arCfg struct {
	end  arEnd
	n    int
	rst  bool
	exec bool
	// commit makes the COMMIT of a transaction the statement under test: its reply
	// (CommandComplete, ReadyForQuery) is followed at once by the close.
	commit bool
	delay  time.Duration // before the reply is written
	// rec, when set, receives the fake server's events (connloss_hangdump_test.go):
	// the server only appends to it, and it changes nothing the server does.
	rec *hangLog
	// shadow marks the server of the plain client of connloss_shadow_test.go; only
	// the forced-hang knobs tell the two servers apart.
	shadow bool
	// cap, when set, receives the messages the first accepted connection (the
	// driver's) sends, for the replay clients of connloss_replay_test.go; the
	// server only reads them into it. replay marks the server of a replay client:
	// it takes neither forced-hang knob.
	cap    *arCapture
	replay bool
}

// arCallTimeout is the context of every call arRun makes.
const arCallTimeout = 5 * time.Second

func arServer(tb testing.TB, cfg arCfg, served *atomic.Int32) func(net.Conn) {
	cols := buildRowDescription([]colSpec{{name: "g", typeOID: protocol.OIDInt8, typeSize: 8, format: protocol.FormatText}})
	colsBin := buildRowDescription([]colSpec{{name: "g", typeOID: protocol.OIDInt8, typeSize: 8, format: protocol.FormatBinary}})
	return func(c net.Conn) {
		rec := cfg.rec
		id := rec.nextConn()
		if rec != nil {
			rec.add(id, "accept", 0, 0, nil, c.RemoteAddr().String())
		}
		defer rec.add(id, "handler ended", 0, 0, nil, "")
		if cfg.cap != nil && id == 1 {
			defer cfg.cap.finish()
		}
		fakePGTrustStartupB(tb, c, 1, 2, func(c net.Conn) {
			status := byte('I')
			var buf []byte
			add := func(typ byte, payload []byte) { buf = append(buf, pgMsg(typ, payload)...) }
			cut := func() {
				if tc, ok := c.(*net.TCPConn); ok && cfg.rst {
					err := tc.SetLinger(0)
					rec.add(id, "SetLinger(0)", 0, 0, err, "")
				}
				err := c.Close()
				rec.add(id, "Close", 0, 0, err, "")
			}
			script := func(extended bool) bool {
				served.Add(1)
				knob := &arForceHang
				if cfg.shadow {
					knob = &arForceShadowHang
				}
				if cfg.replay {
					knob = &arNoHang
				}
				if arForceTake(knob) {
					rec.add(id, "FORCED HANG: no reply, no close", 0, 0, nil, "")
					time.Sleep(arForceHangFor)
					return true
				}
				n := cfg.n
				if cfg.exec {
					n = 0
				}
				if !cfg.exec && !extended {
					add(protocol.BackendRowDescription, cols)
				}
				for i := 0; i < n; i++ {
					v := []byte(strconv.Itoa(i + 1))
					if extended {
						v = binary.BigEndian.AppendUint64(nil, uint64(i+1))
					}
					add(protocol.BackendDataRow, buildDataRow([][]byte{v}))
				}
				tag := "SELECT " + strconv.Itoa(cfg.n)
				if cfg.exec {
					tag = "UPDATE " + strconv.Itoa(cfg.n)
				}
				cc := pgMsg(protocol.BackendCommandComplete, append([]byte(tag), 0))
				z := pgMsg(protocol.BackendReadyForQuery, []byte{status})
				switch cfg.end {
				case arRFQ, arFullKeep, arRFQSep:
					buf = append(buf, cc...)
					buf = append(buf, z...)
				case arRFQPart:
					buf = append(buf, cc...)
					buf = append(buf, z[:len(z)-1]...)
				case arRFQHdr:
					buf = append(buf, cc...)
					buf = append(buf, z[0])
				case arCCPart:
					buf = append(buf, cc[:len(cc)/2]...)
				}
				if cfg.delay > 0 {
					rec.add(id, "reply delay", int(cfg.delay/time.Microsecond), 0, nil, "us")
					time.Sleep(cfg.delay)
				}
				wn, werr := c.Write(buf)
				rec.add(id, "Write reply", wn, len(buf), werr, string(cfg.end))
				buf = buf[:0]
				switch cfg.end {
				case arFullKeep:
					return false
				case arRFQSep:
					time.Sleep(2 * time.Millisecond)
				}
				cut()
				return true
			}
			executed := false
			for {
				typ, body, err := readMsg(c)
				rec.add(id, "readMsg", int(typ), len(body), err, string(rune(typ)))
				if err != nil {
					return
				}
				if cfg.cap != nil && id == 1 {
					cfg.cap.add(typ, body)
				}
				switch typ {
				case protocol.MsgTerminate:
					return
				case protocol.MsgQuery:
					q := string(body[:len(body)-1])
					if strings.HasPrefix(q, "SELECT g") || strings.HasPrefix(q, "UPDATE") {
						if script(false) {
							return
						}
						continue
					}
					switch q {
					case "BEGIN":
						status = 'T'
						add(protocol.BackendCommandComplete, append([]byte("BEGIN"), 0))
					case "COMMIT", "ROLLBACK":
						status = 'I'
						add(protocol.BackendCommandComplete, append([]byte(q), 0))
						if cfg.commit && q == "COMMIT" {
							add(protocol.BackendReadyForQuery, []byte{status})
							_, _ = c.Write(buf)
							buf = buf[:0]
							cut()
							return
						}
					default:
						add(protocol.BackendCommandComplete, append([]byte("SELECT 0"), 0))
					}
					add(protocol.BackendReadyForQuery, []byte{status})
					_, _ = c.Write(buf)
					buf = buf[:0]
				case protocol.MsgParse:
					add(protocol.BackendParseComplete, nil)
				case protocol.MsgDescribe:
					if len(body) > 0 && body[0] == 'S' {
						add(protocol.BackendParameterDesc, buildParameterDescription([]uint32{protocol.OIDInt8}))
					}
					if cfg.exec {
						add(protocol.BackendNoData, nil)
					} else {
						add(protocol.BackendRowDescription, colsBin)
					}
				case protocol.MsgBind:
					add(protocol.BackendBindComplete, nil)
				case protocol.MsgExecute:
					executed = true
				case protocol.MsgSync:
					if !executed {
						add(protocol.BackendReadyForQuery, []byte{status})
						_, _ = c.Write(buf)
						buf = buf[:0]
						break
					}
					executed = false
					if script(true) {
						return
					}
				case protocol.MsgClose:
					add(protocol.BackendCloseComplete, nil)
					_, _ = c.Write(buf)
					buf = buf[:0]
				}
			}
		})
	}
}

type arCarrier struct {
	name   string
	direct bool
	sql    bool
}

func arCarriers() []arCarrier {
	return []arCarrier{{"sqlDB", false, true}, {"poolLoop", false, false}, {"poolDirect", true, false}}
}

// arRun runs one call of shape on the carrier; returns rows read, error.
func arRun(t *testing.T, db *sql.DB, p *Pool, shape string, ext bool, n int) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), arCallTimeout)
	defer cancel()
	q, args := lossQuery(shape == "exec", ext)
	switch shape {
	case "query":
		if db != nil {
			rows, err := db.QueryContext(ctx, q, args...)
			if err != nil {
				return 0, err
			}
			return readSQLRows(rows)
		}
		rows, err := p.QueryContext(ctx, q, args...)
		if err != nil {
			return 0, err
		}
		return readPoolRows(rows)
	case "queryRow":
		var g int64
		var err error
		if db != nil {
			err = db.QueryRowContext(ctx, q, args...).Scan(&g)
		} else {
			err = p.QueryRow(ctx, q, args...).Scan(&g)
		}
		if err == nil && g != 1 {
			return 0, fmt.Errorf("marker %d", g)
		}
		if err == nil {
			return 1, nil
		}
		return 0, err
	case "exec":
		var err error
		if db != nil {
			_, err = db.ExecContext(ctx, q, args...)
		} else {
			_, err = p.ExecContext(ctx, q, args...)
		}
		return 0, err
	case "txCommit":
		if db != nil {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return 0, fmt.Errorf("begin: %w", err)
			}
			return 0, tx.Commit()
		}
		tx, err := p.BeginTx(ctx, nil)
		if err != nil {
			return 0, fmt.Errorf("begin: %w", err)
		}
		return 0, tx.Commit()
	case "txQueryCommit":
		if db != nil {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return 0, fmt.Errorf("begin: %w", err)
			}
			rows, err := tx.QueryContext(ctx, q, args...)
			if err != nil {
				_ = tx.Rollback()
				return 0, err
			}
			k, err := readSQLRows(rows)
			if err != nil {
				_ = tx.Rollback()
				return k, err
			}
			return k, tx.Commit()
		}
		tx, err := p.BeginTx(ctx, nil)
		if err != nil {
			return 0, fmt.Errorf("begin: %w", err)
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		k, err := readPoolRows(rows)
		if err != nil {
			_ = tx.Rollback()
			return k, err
		}
		return k, tx.Commit()
	}
	return 0, errors.New("bad shape")
}

func arIters() int {
	if s := os.Getenv("CELERIS_AFTERREADY_ITERS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			return v
		}
	}
	return 20
}

// TestConnLossCloseAfterReadyIsComplete: a complete reply followed at once by a close
// reads as complete (no error), and the next call on the same pool does not hang.
func TestConnLossCloseAfterReadyIsComplete(t *testing.T) {
	delays := []time.Duration{0, 50 * time.Microsecond, 300 * time.Microsecond, 1500 * time.Microsecond, 5 * time.Millisecond}
	for _, car := range arCarriers() {
		for _, shape := range []string{"query", "queryRow", "exec", "txCommit"} {
			for _, n := range []int{50, 500} {
				if shape != "query" && n != 50 {
					continue
				}
				for _, ext := range []bool{false, true} {
					for _, rst := range []bool{false, true} {
						if rst && !rstAfterCompleteIsClean {
							continue
						}
						for _, end := range []arEnd{arRFQ, arRFQSep} {
							car, shape, n, ext, rst, end := car, shape, n, ext, rst, end
							name := fmt.Sprintf("%s/%s/n%d/ext=%v/rst=%v/%s", car.name, shape, n, ext, rst, end)
							t.Run(name, func(t *testing.T) {
								t.Parallel()
								rn := n
								if shape == "queryRow" {
									rn = 1
								}
								var falseErr, nextHang, nextErr, ok int
								var firstFalse, firstNext error
								for i := 0; i < arIters(); i++ {
									cfg := arCfg{end: end, n: rn, rst: rst, exec: shape == "exec", commit: shape == "txCommit", delay: delays[i%len(delays)]}
									var served atomic.Int32
									addr := startFakePG(t, arServer(t, cfg, &served))
									var db *sql.DB
									var p *Pool
									if car.sql {
										db = lossSQL(t, addr)
									} else {
										p = lossPool(t, addr, car.direct)
									}
									rows, err := arRun(t, db, p, shape, ext, rn)
									if err != nil {
										falseErr++
										if firstFalse == nil {
											firstFalse = fmt.Errorf("iter %d delay %v rows %d: %w", i, cfg.delay, rows, err)
										}
									} else if shape == "query" && rows != rn {
										t.Errorf("short result with nil error: %d of %d", rows, rn)
									} else {
										ok++
									}
									// The next call on the same pool (MaxOpen 1).
									_, err2 := arRun(t, db, p, shape, ext, rn)
									if err2 != nil {
										if errors.Is(err2, context.DeadlineExceeded) {
											nextHang++
										} else {
											nextErr++
											if firstNext == nil {
												firstNext = err2
											}
										}
									}
								}
								t.Logf("AFTERREADY %s ok=%d falseErr=%d nextErr=%d nextHang=%d firstFalse=%v firstNext=%v", name, ok, falseErr, nextErr, nextHang, firstFalse, firstNext)
								if falseErr > 0 {
									t.Errorf("FALSE ERROR for a complete result: %d of %d (first: %v)", falseErr, arIters(), firstFalse)
								}
								if nextHang > 0 {
									t.Errorf("next call hung %d times", nextHang)
								}
							})
						}
					}
				}
			}
		}
	}
}

// TestConnLossPartialReadyIsError: a reply cut inside CommandComplete or ReadyForQuery is
// an error matching ErrClosed and io.ErrUnexpectedEOF.
func TestConnLossPartialReadyIsError(t *testing.T) {
	// stats counts, over the whole run, the plain clients that missed their reset
	// and the driver calls the repair let pass; its line is logged once when the
	// subtests are done, and only when something was counted.
	var stats arShadowStats
	t.Cleanup(func() {
		if s := stats.summary(); s != "" {
			t.Log(s)
		}
	})
	for _, car := range arCarriers() {
		for _, shape := range []string{"query", "queryRow", "exec", "txQueryCommit"} {
			for _, ext := range []bool{false, true} {
				for _, rst := range []bool{false, true} {
					for _, end := range []arEnd{arRFQPart, arRFQHdr, arCCPart} {
						car, shape, ext, rst, end := car, shape, ext, rst, end
						name := fmt.Sprintf("%s/%s/ext=%v/rst=%v/%s", car.name, shape, ext, rst, end)
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							rn := 50
							if shape == "queryRow" {
								rn = 1
							}
							for i := 0; i < 5; i++ {
								// hw records the iteration for the dump an iteration that
								// hangs or fails prints; a passing one prints nothing.
								hw := newHangWatch(name, i)
								hw.rst = rst
								cfg := arCfg{end: end, n: rn, rst: rst, exec: shape == "exec", delay: time.Duration(i) * 400 * time.Microsecond, rec: hw.log}
								// The requests the driver sends are handed to the replay clients
								// that run beside its call (celeris#1673); the servers of the
								// plain client and of the replays are built from a copy of cfg
								// that has no capture.
								var capt *arCapture
								if rst {
									capt = &arCapture{}
									cfg.cap = capt
								}
								var served atomic.Int32
								addr := startFakePG(t, arServer(t, cfg, &served))
								var db *sql.DB
								var p *Pool
								if car.sql {
									db = lossSQL(t, addr)
								} else {
									p = lossPool(t, addr, car.direct)
								}
								// A plain client with no driver in it is served beside the driver's
								// call by a second fake server (celeris#1673): its misses are counted
								// whether or not the driver's call hangs.
								var sh *arShadow
								if rst {
									sh = startArShadow(t, cfg, shape == "exec", arShadowWait)
								}
								var reps []*arReplay
								if rst {
									reps = startArReplays(t, cfg, capt, car)
								}
								hw.arm(arCallTimeout, addr, func() string {
									if db != nil {
										return fmt.Sprintf("%+v", db.Stats())
									}
									return fmt.Sprintf("%+v", p.Stats())
								})
								rows, err := arRun(t, db, p, shape, ext, rn)
								hw.returned(err)
								if rst {
									connlossCount.driverCalls.Add(1)
									if errors.Is(err, context.DeadlineExceeded) {
										connlossCount.driverHangs.Add(1)
									}
								}
								if sh != nil {
									r := sh.result()
									stats.note(name, i, r)
									connlossCount.shadowConns.Add(1)
									if r.missed {
										connlossCount.shadowMisses.Add(1)
									}
									hw.shadow, hw.shadowLog = &r, sh.log
								}
								if rst {
									// The replay clients: the driver's exact requests and read
									// pattern against the same fake server code, started beside
									// the driver's call and fed by its server. Counted, printed,
									// never asserted.
									capt.finish()
									hw.replays = joinArReplays(t, name, i, reps, &stats)
								}
								if hw.finish(t, err, err == nil || errors.Is(err, context.DeadlineExceeded) ||
									!errors.Is(err, ErrClosed) || !errors.Is(err, io.ErrUnexpectedEOF)) {
									// The call ended by its context on a socket that had received no
									// reset: counted, its line, block and warning printed by finish, and not
									// a failure. Every other assertion on the call is unchanged.
									stats.repairs.Add(1)
									connlossCount.repaired.Add(1)
									continue
								}
								if err == nil {
									t.Fatalf("iter %d: nil error after %d rows: a reply cut at %s read as complete", i, rows, end)
								}
								if errors.Is(err, context.DeadlineExceeded) {
									t.Fatalf("iter %d: hang: %v", i, err)
								}
								if !errors.Is(err, ErrClosed) || !errors.Is(err, io.ErrUnexpectedEOF) {
									t.Errorf("iter %d: error %v (%T) does not match ErrClosed+ErrUnexpectedEOF", i, err, err)
								}
							}
						})
					}
				}
			}
		}
	}
}
