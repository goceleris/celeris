//go:build linux

package celeris

// Throwaway probe, never merged: counts the instructions an ordinary HTTP/2
// request executes from (*Processor).runHandler to the route's handler, by
// single-stepping the optimised test binary under gdb and naming each address
// from `go tool objdump`.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/conn"
)

var probeArmed int

//go:noinline
func probeArm1505() { probeArmed++ }

//go:noinline
func probeOrdinary1505(*Context) error { return nil }

//go:noinline
func probeStream1505(c *Context) error { return c.String(200, "sse") }

// sse route pattern ("" for none), ordinary route pattern, request path.
var probeShapes = []struct{ name, sse, ordinary, path string }{
	{"static", "/events", "/api/users", "/api/users"},
	{"param", "/events", "/users/:id", "/users/42"},
	{"same-prefix", "/events", "/events-stats", "/events-stats"},
	{"prefix-before-param", "/rooms/:room/events", "/rooms/:room", "/rooms/7"},
	{"sse-starts-with-param", "/:tenant/events", "/api/users", "/api/users"},
	{"no-sse-route", "", "/api/users", "/api/users"},
	{"long-static", "/events", "/api/v1/organizations/acme-corporation/projects/widget-factory/x", "/api/v1/organizations/acme-corporation/projects/widget-factory/x"},
	{"long-param", "/events", "/api/v1/organizations/:org/projects/:project/items", "/api/v1/organizations/acme-corp/projects/widget-factory/items"},
}



func probeChild(shape string) {
	server := os.Getenv("PROBE_SERVER")
	s := New(Config{AsyncHandlers: server == "async-handlers"})
	if server == "other-async" {
		s.GET("/db", func(*Context) error { return nil }).Async()
	}
	for _, sh := range probeShapes {
		if sh.name != shape {
			continue
		}
		if sh.sse != "" {
			h := HandlerFunc(probeStream1505)
			probeMark1505(h)
			r := s.GET(sh.sse, h)
			if os.Getenv("PROBE_ASYNC") == "1" {
				r.Async()
			}
		} else {
			s.GET("/slow", func(c *Context) error { return nil }).Async()
		}
		s.GET(sh.ordinary, probeOrdinary1505)
		ra := &routerAdapter{server: s}
		ra.buildUnmatchedChains()
		write := func([]byte) {}
		state := conn.NewH2State(ra, conn.H2Config{}, write, nil)
		feed := func(b []byte) {
			if err := conn.ProcessH2(context.Background(), b, state, ra, write, conn.H2Config{}); err != nil {
				panic(err)
			}
		}
		var first bytes.Buffer
		first.WriteString(http2.ClientPreface)
		_ = http2.NewFramer(&first, nil).WriteSettings()
		feed(first.Bytes())
		var block bytes.Buffer
		enc := hpack.NewEncoder(&block)
		request := func(id uint32) []byte {
			block.Reset()
			for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "localhost"}, {":path", sh.path}, {"user-agent", "probe"}, {"accept", "*/*"}} {
				_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
			}
			var out bytes.Buffer
			_ = http2.NewFramer(&out, nil).WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: block.Bytes(), EndStream: true, EndHeaders: true})
			return out.Bytes()
		}
		for id := uint32(1); id < 21; id += 2 {
			feed(request(id))
		}
		measured := request(21)
		probeArm1505()
		feed(measured)
		return
	}
	panic("unknown shape " + shape)
}

const probeGDB = `
import gdb, os
gdb.execute('set pagination off')
gdb.execute('set confirm off')
gdb.execute('handle SIGURG nostop noprint pass')
def brk(a): gdb.execute('break *' + a)
brk(os.environ['A_ARM'])
gdb.execute('run')
gdb.execute('delete')
# A stepped goroutine runs so long that the scheduler preempts it at the next
# prologue and it leaves this thread: make runtime.preemptone return at once.
import platform
ret = b'\xc3' if platform.machine() == 'x86_64' else b'\xc0\x03\x5f\xd6'
gdb.selected_inferior().write_memory(int(os.environ['A_PRE'], 16), ret)
brk(os.environ['A_RUN'])
gdb.execute('continue')
end = int(os.environ['A_END'], 16)
lo = int(os.environ['A_LO'], 16)
hi = int(os.environ['A_HI'], 16)
out = open(os.environ['PROBE_OUT'], 'w')
n = 0
prev = 0
while n < 100000:
    pc = gdb.selected_frame().pc()
    if pc == end:
        out.write('END\n')
        break
    if pc < lo or pc > hi:
        # The vDSO (a clock read): its sequence-lock loop never ends under
        # single steps. Run to the instruction after the call.
        size = gdb.selected_frame().architecture().disassemble(prev, count=1)[0]['length']
        gdb.execute('tbreak *0x%x' % (prev + size))
        gdb.execute('continue', to_string=True)
        out.write('VDSO\n')
        prev = 0
        continue
    out.write('%x\n' % pc)
    prev = pc
    n += 1
    gdb.execute('stepi', to_string=True)
out.close()
gdb.execute('kill')
`

type probeIns struct{ fn, text string }

func TestProbeInstr1505(t *testing.T) {
	if shape := os.Getenv("PROBE_SHAPE"); shape != "" {
		probeChild(shape)
		return
	}
	run := func(name string, args ...string) []byte {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return out
	}
	if _, err := exec.LookPath("gdb"); err != nil {
		run("sudo", "apt-get", "update", "-qq")
		run("sudo", "apt-get", "install", "-y", "-qq", "gdb")
	}
	dir := t.TempDir()
	bin := dir + "/probe.bin"
	run("go", "test", "-c", "-o", bin, ".")
	form := os.Getenv("PROBE_TREE")
	if b, err := os.ReadFile(".github/probe-tree"); err == nil {
		form = strings.TrimSpace(string(b))
	}
	t.Logf("PROBE tree=%s arch=%s %s", form, runtime.GOARCH, runtime.Version())

	ins := map[uint64]probeIns{}
	entry := map[string]uint64{}
	sc := bufio.NewScanner(bytes.NewReader(run("go", "tool", "objdump", bin)))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := regexp.MustCompile(`^\s*\S+\s+0x([0-9a-f]+)\s+[0-9a-f]+\s+(.*)$`)
	fn := ""
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, "TEXT ") {
			fn = strings.TrimSuffix(strings.Fields(l)[1], "(SB)")
			continue
		}
		if m := line.FindStringSubmatch(l); m != nil {
			a, _ := strconv.ParseUint(m[1], 16, 64)
			ins[a] = probeIns{fn, strings.Join(strings.Fields(m[2]), " ")}
			if _, ok := entry[fn]; !ok {
				entry[fn] = a
			}
		}
	}
	const mod = "github.com/goceleris/celeris"
	addr := func(sym string) string {
		a, ok := entry[sym]
		if !ok {
			t.Fatalf("no symbol %s", sym)
		}
		return fmt.Sprintf("0x%x", a)
	}
	arm := addr(mod + ".probeArm1505")
	runH := addr(mod + "/internal/protocol/h2/stream.(*Processor).runHandler")
	hs := entry[mod+".(*routerAdapter).HandleStream"]
	end := addr(mod + ".probeOrdinary1505")
	var lo, hi uint64 = ^uint64(0), 0
	for a := range ins {
		lo, hi = min(lo, a), max(hi, a)
	}
	script := dir + "/step.py"
	if err := os.WriteFile(script, []byte(probeGDB), 0o600); err != nil {
		t.Fatal(err)
	}
	short := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, mod+"/internal/", ""), mod+".", "celeris.") }
	logged := map[string]bool{}
	for _, sh := range probeShapes {
		for _, variant := range []string{"sse-only 0", "sse-only 1", "other-async 0", "other-async 1", "async-handlers 0", "async-handlers 1"} {
			server, async, _ := strings.Cut(variant, " ")
			if sh.sse == "" && (async == "1" || server == "other-async") {
				continue
			}
			var results []string
			for rep := range 2 {
				outf := fmt.Sprintf("%s/%s-%s-%s-%d", dir, sh.name, server, async, rep)
				cmd := exec.Command("gdb", "--batch", "-nx", "-q", "-x", script, "--args", bin, "-test.run=^TestProbeInstr1505$")
				cmd.Env = append(os.Environ(), "PROBE_SHAPE="+sh.name, "PROBE_SERVER="+server, "PROBE_ASYNC="+async, "PROBE_OUT="+outf,
					"A_ARM="+arm, "A_PRE="+addr("runtime.preemptone"), "A_RUN="+runH, "A_END="+end, fmt.Sprintf("A_LO=0x%x", lo), fmt.Sprintf("A_HI=0x%x", hi), "GOMAXPROCS=1", "GOGC=off", "GODEBUG=asyncpreemptoff=1")
				gout, err := cmd.CombinedOutput()
				b, rerr := os.ReadFile(outf)
				for try := 0; try < 4 && (err != nil || rerr != nil || !bytes.HasSuffix(b, []byte("END\n"))); try++ {
					t.Logf("%s async=%s: retry %d (%v %v)", sh.name, async, try+1, err, rerr)
					again := exec.Command(cmd.Args[0], cmd.Args[1:]...)
					again.Env = cmd.Env
					gout, err = again.CombinedOutput()
					b, rerr = os.ReadFile(outf)
				}
				if err != nil || rerr != nil || !bytes.HasSuffix(b, []byte("END\n")) {
					f := strings.Fields(string(b))
					tail := f[max(0, len(f)-40):]
					for i, x := range tail {
						a, _ := strconv.ParseUint(x, 16, 64)
						tail[i] = fmt.Sprintf("%s %s %s", x, short(ins[a].fn), ins[a].text)
					}
					t.Fatalf("%s async=%s: the handler (%s) was not reached after %d steps: %v %v\n%s\n...gdb: %s", sh.name, async, end, len(f), err, rerr, strings.Join(tail, "\n"), gout[max(0, len(gout)-3000):])
				}
				var pcs []uint64
				vdso := 0
				for _, f := range strings.Fields(string(b)) {
					if f == "END" {
						break
					}
					if f == "VDSO" {
						vdso++
						continue
					}
					a, _ := strconv.ParseUint(f, 16, 64)
					pcs = append(pcs, a)
				}
				cut := -1
				for i, a := range pcs {
					if a == hs {
						cut = i
						break
					}
				}
				if cut < 0 {
					t.Fatalf("%s async=%s: HandleStream not on the path", sh.name, async)
				}
				results = append(results, fmt.Sprintf("dispatch=%d handle=%d total=%d vdso=%d", cut, len(pcs)-cut, len(pcs), vdso))
				key := sh.name + " " + variant
				if !logged[key] {
					logged[key] = true
					per := map[string]int{}
					for _, a := range pcs[:cut] {
						per[short(ins[a].fn)]++
					}
					var names []string
					for k := range per {
						names = append(names, k)
					}
					sort.Slice(names, func(i, j int) bool { return per[names[i]] > per[names[j]] })
					for _, k := range names {
						t.Logf("PROBE-FN tree=%s shape=%s server=%s async=%s %5d %s", form, sh.name, server, async, per[k], k)
					}
				}
			}
			t.Logf("PROBE-COUNT tree=%s arch=%s shape=%s server=%s async=%s | %s", form, runtime.GOARCH, sh.name, server, async, strings.Join(results, " | "))
		}
	}
}
