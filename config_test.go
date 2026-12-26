package celeris

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/resource"
)

// ---- from config_h2_documented_defaults_test.go ----

// configFieldDoc returns the doc comment of the Config field name in
// config.go, with its whitespace normalised so a sentence may wrap anywhere.
func configFieldDoc(t *testing.T, name string) string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "config.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			ts := sp.(*ast.TypeSpec)
			st, ok := ts.Type.(*ast.StructType)
			if ts.Name.Name != "Config" || !ok {
				continue
			}
			for _, fl := range st.Fields.List {
				for _, n := range fl.Names {
					if n.Name == name && fl.Doc != nil {
						return strings.Join(strings.Fields(fl.Doc.Text()), " ")
					}
				}
			}
		}
	}
	t.Fatalf("positive control: config.go has no documented Config.%s", name)
	return ""
}

// documentedDefault is the number in the "(default N)" of a field's godoc,
// with an optional unit: KiB and MiB are 1<<10 and 1<<20, and MB is read as
// 1<<20 as well, which is what Config.MaxHeaderBytes documents.
var documentedDefault = regexp.MustCompile(`\(default (\d+)(?: (KiB|MiB|MB))?[,)]`)

func parseDocumentedDefault(t *testing.T, field, doc string) uint64 {
	t.Helper()
	m := documentedDefault.FindStringSubmatch(doc)
	if m == nil {
		t.Fatalf("Config.%s: godoc states no \"(default N)\": %q", field, doc)
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	switch m[2] {
	case "KiB":
		n <<= 10
	case "MiB", "MB":
		n <<= 20
	}
	return n
}

// TestH2DocumentedDefaultsMatchResolved fails when the default that the godoc
// of an HTTP/2 Config field states differs from the value the server resolves
// for a zero Config. The resolved value is the one the engines are given:
// Config.toResourceConfig followed by resource.Config.WithDefaults.
func TestH2DocumentedDefaultsMatchResolved(t *testing.T) {
	rc := Config{}.toResourceConfig().WithDefaults()
	fields := []struct {
		name string
		real uint64
	}{
		{"MaxConcurrentStreams", uint64(rc.MaxConcurrentStreams)},
		{"MaxFrameSize", uint64(rc.MaxFrameSize)},
		{"InitialWindowSize", uint64(rc.InitialWindowSize)},
		{"MaxHeaderBytes", uint64(rc.MaxHeaderBytes)},
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			if f.real == 0 {
				t.Fatalf("positive control: Config{} resolves %s to 0", f.name)
			}
			doc := configFieldDoc(t, f.name)
			if got := parseDocumentedDefault(t, f.name, doc); got != f.real {
				t.Errorf("Config.%s godoc says default %d, a zero Config resolves to %d: %q",
					f.name, got, f.real, doc)
			}
		})
	}
}

// ---- from config_h2upgrade_964_test.go ----

// TestToResourceConfig_H2Upgrade is the resolution table for
// Config.EnableH2Upgrade (celeris#964), taken the way the server takes it:
// toResourceConfig, then WithDefaults, which runs again in every engine
// constructor (three times through adaptive), so the value must hold across
// passes. nil keeps the protocol-dependent default; a non-nil value is final,
// including &false on Auto, which WithDefaults used to turn back into true.
func TestToResourceConfig_H2Upgrade(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name     string
		protocol Protocol
		enable   *bool
		want     bool
	}{
		{"auto/nil enables", Auto, nil, true},
		{"auto/true enables", Auto, &yes, true},
		{"auto/false disables", Auto, &no, false},
		{"zero-protocol/nil enables", Protocol(0), nil, true},
		{"zero-protocol/false disables", Protocol(0), &no, false},
		{"h2c/nil disabled", H2C, nil, false},
		{"h2c/true enables", H2C, &yes, true},
		{"h2c/false disabled", H2C, &no, false},
		{"http1/nil disabled", HTTP1, nil, false},
		{"http1/true enables", HTTP1, &yes, true},
		{"http1/false disabled", HTTP1, &no, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := Config{Protocol: tc.protocol, EnableH2Upgrade: tc.enable}.toResourceConfig()
			if rc.EnableH2Upgrade != tc.want {
				t.Fatalf("toResourceConfig: EnableH2Upgrade = %v, want %v", rc.EnableH2Upgrade, tc.want)
			}
			for pass := 1; pass <= 3; pass++ {
				rc = rc.WithDefaults()
				if rc.EnableH2Upgrade != tc.want {
					t.Fatalf("WithDefaults pass %d: EnableH2Upgrade = %v, want %v", pass, rc.EnableH2Upgrade, tc.want)
				}
			}
		})
	}
}

// ---- from config_test.go ----

// TestMemoryLimitBytesWiring pins that the public Config.MemoryLimitBytes
// reaches resource.Resources through toResourceConfig — without it the knob
// is unreachable and SetMemoryLimit never fires (the B1.1 wiring gap).
func TestMemoryLimitBytesWiring(t *testing.T) {
	const want = 512 << 20
	rc := Config{MemoryLimitBytes: want}.toResourceConfig()
	if rc.Resources.MemoryLimitBytes != want {
		t.Fatalf("MemoryLimitBytes not wired: got %d, want %d", rc.Resources.MemoryLimitBytes, want)
	}
	// 0 (unset) must pass through as 0 so celeris never touches the GC implicitly.
	if rc := (Config{}).toResourceConfig(); rc.Resources.MemoryLimitBytes != 0 {
		t.Fatalf("unset MemoryLimitBytes must map to 0, got %d", rc.Resources.MemoryLimitBytes)
	}
}

func TestDeriveMemoryLimitRoot(t *testing.T) {
	const mib = 1 << 20
	if got := DeriveMemoryLimit(4); got != 256*mib { // 4*32=128 MiB < 256 floor
		t.Fatalf("DeriveMemoryLimit(4) = %d, want %d", got, 256*mib)
	}
	if got := DeriveMemoryLimit(16); got != 512*mib {
		t.Fatalf("DeriveMemoryLimit(16) = %d, want %d", got, 512*mib)
	}
}

// ---- from gcpercent_756_test.go ----

// These tests change the PROCESS-GLOBAL GC target, so none of them runs in
// parallel, and each puts the value back (restoreGC) however it ends.

// restoreGC records the current GC target and puts it back when the test ends.
func restoreGC(t *testing.T) int {
	t.Helper()
	orig := debug.SetGCPercent(100)
	debug.SetGCPercent(orig)
	t.Cleanup(func() {
		debug.SetGCPercent(orig)
		// A failed test must not leak an active opt-in into the next one.
		gcCoord.mu.Lock()
		gcCoord.active = 0
		gcCoord.mu.Unlock()
	})
	return orig
}

// currentGC reads the process GC target WITHOUT writing it (a write-and-restore
// read would race with a concurrent apply).
func currentGC() int {
	cur, ok := gcPercentNow()
	if !ok {
		panic("runtime/metrics sample /gc/gogc:percent is not available")
	}
	return cur
}

func TestGCPercentWiring756(t *testing.T) {
	if rc := (Config{GCPercent: 400}).toResourceConfig(); rc.Resources.GCPercent != 400 {
		t.Fatalf("GCPercent not wired: got %d, want 400", rc.Resources.GCPercent)
	}
	if rc := (Config{}).toResourceConfig(); rc.Resources.GCPercent != 0 {
		t.Fatalf("unset GCPercent must map to 0, got %d", rc.Resources.GCPercent)
	}
	// A negative value must reach Validate, not be dropped by a guard.
	rc := (Config{GCPercent: -1}).toResourceConfig().WithDefaults()
	if rc.Resources.GCPercent != -1 {
		t.Fatalf("negative GCPercent must reach validation, got %d", rc.Resources.GCPercent)
	}
	if errs := rc.Validate(); len(errs) == 0 {
		t.Fatal("GCPercent -1 must fail validation (it would switch the collector off)")
	}
}

func TestGCPercentValidation756(t *testing.T) {
	for _, pct := range []int{0, 1, 100, 400, 1000} {
		rc := (Config{GCPercent: pct}).toResourceConfig().WithDefaults()
		for _, err := range rc.Validate() {
			t.Errorf("GCPercent %d: unexpected validation error: %v", pct, err)
		}
	}
	for _, pct := range []int{-1, -100} {
		rc := (Config{GCPercent: pct}).toResourceConfig().WithDefaults()
		if errs := rc.Validate(); len(errs) == 0 {
			t.Errorf("GCPercent %d: want a validation error", pct)
		}
	}
}

func TestGCPercentDefaultOffLeavesRuntime756(t *testing.T) {
	orig := restoreGC(t)
	debug.SetGCPercent(237) // an embedder's own setting
	var g gcPercentState
	g.apply(0)
	if got := currentGC(); got != 237 {
		t.Fatalf("GCPercent 0 changed the process GC target: got %d, want 237", got)
	}
	g.restore()
	if got := currentGC(); got != 237 {
		t.Fatalf("restore with nothing applied changed the target: got %d, want 237", got)
	}
	_ = orig
}

func TestGCPercentApplyRestore756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(150)
	var g gcPercentState
	g.apply(400)
	if got := currentGC(); got != 400 {
		t.Fatalf("after apply: got %d, want 400", got)
	}
	g.restore()
	if got := currentGC(); got != 150 {
		t.Fatalf("after restore: got %d, want the previous 150", got)
	}
	g.restore() // idempotent
	if got := currentGC(); got != 150 {
		t.Fatalf("second restore changed the target: got %d, want 150", got)
	}
}

// The option beats the GOGC environment variable: the runtime reads GOGC once
// at init, so a value that came from it is just the "previous" target here.
func TestGCPercentOverridesEnvValue756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(50) // what GOGC=50 would have left in force
	var g gcPercentState
	g.apply(400)
	if got := currentGC(); got != 400 {
		t.Fatalf("the option must win over the GOGC value: got %d, want 400", got)
	}
	g.restore()
	if got := currentGC(); got != 50 {
		t.Fatalf("restore must bring back the GOGC value: got %d, want 50", got)
	}
}

// Last writer wins: when another writer changed the target after apply, restore
// must leave that value alone.
func TestGCPercentRestoreKeepsForeignValue756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	var g gcPercentState
	g.apply(400)
	debug.SetGCPercent(250) // another writer
	g.restore()
	if got := currentGC(); got != 250 {
		t.Fatalf("restore overwrote another writer's value: got %d, want 250", got)
	}
}

func TestGCPercentTwoServers756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	var a, b gcPercentState
	a.apply(400)
	b.apply(300) // the last value written stays in force
	if got := currentGC(); got != 300 {
		t.Fatalf("two servers: got %d, want 300", got)
	}
	a.restore() // another server still runs: nothing changes
	if got := currentGC(); got != 300 {
		t.Fatalf("first server's shutdown must keep the value while another runs: got %d, want 300", got)
	}
	b.restore() // the last one out puts the ORIGINAL value back
	if got := currentGC(); got != 100 {
		t.Fatalf("after both stopped the original target must be back: got %d, want 100", got)
	}
	assertGCCoordIdle(t)
}

// Same value, overlapping lifetimes: the first server to stop must not revert
// the target while the second still runs (Opus B1, PR 1310).
func TestGCPercentTwoServersSameValue756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	var a, b gcPercentState
	a.apply(400)
	b.apply(400)
	a.restore()
	if got := currentGC(); got != 400 {
		t.Fatalf("A stopped while B runs: target reverted to %d, want 400", got)
	}
	b.restore()
	if got := currentGC(); got != 100 {
		t.Fatalf("both stopped: got %d, want the original 100", got)
	}
	assertGCCoordIdle(t)
}

// Different values, either stop order: the original value is back at the end.
func TestGCPercentTwoServersEitherOrder756(t *testing.T) {
	for _, firstOut := range []string{"A", "B"} {
		t.Run("first out "+firstOut, func(t *testing.T) {
			restoreGC(t)
			debug.SetGCPercent(100)
			var a, b gcPercentState
			a.apply(400)
			b.apply(300)
			if firstOut == "A" {
				a.restore()
			} else {
				b.restore()
			}
			if got := currentGC(); got != 300 {
				t.Fatalf("one server still runs: got %d, want the last write 300", got)
			}
			if firstOut == "A" {
				b.restore()
			} else {
				a.restore()
			}
			if got := currentGC(); got != 100 {
				t.Fatalf("both stopped: got %d, want the original 100", got)
			}
			assertGCCoordIdle(t)
		})
	}
}

// A foreign writer between the servers' stops is left alone at the end.
func TestGCPercentTwoServersForeignWriter756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	var a, b gcPercentState
	a.apply(400)
	b.apply(400)
	a.restore()
	debug.SetGCPercent(250) // another writer
	b.restore()
	if got := currentGC(); got != 250 {
		t.Fatalf("the foreign value must survive: got %d, want 250", got)
	}
	assertGCCoordIdle(t)
}

// The coordinator must be idle again after every test (no leaked opt-in).
func assertGCCoordIdle(t *testing.T) {
	t.Helper()
	gcCoord.mu.Lock()
	defer gcCoord.mu.Unlock()
	if gcCoord.active != 0 {
		t.Fatalf("gcCoord.active = %d after all servers stopped, want 0", gcCoord.active)
	}
}

// A second apply without a restore keeps the first previous value.
func TestGCPercentApplyTwiceKeepsFirstPrev756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	var g gcPercentState
	g.apply(400)
	g.apply(500)
	if got := currentGC(); got != 400 {
		t.Fatalf("second apply must be a no-op: got %d, want 400", got)
	}
	g.restore()
	if got := currentGC(); got != 100 {
		t.Fatalf("restore: got %d, want 100", got)
	}
}

// End to end through a real Server: Start applies the option, Shutdown puts the
// previous value back. The test uses a prebound-free address on loopback.
func TestGCPercentServerLifecycle756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	s := New(Config{Addr: "127.0.0.1:0", Engine: Std, GCPercent: 400})
	s.GET("/", func(c *Context) error { return c.String(200, "ok") })
	errc := make(chan error, 1)
	go func() { errc <- s.Start() }()

	deadline := time.Now().Add(5 * time.Second)
	for currentGC() != 400 {
		if time.Now().After(deadline) {
			t.Fatalf("Start did not apply GCPercent: target is %d", currentGC())
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	<-errc
	if got := currentGC(); got != 100 {
		t.Fatalf("Shutdown must put the previous GC target back: got %d, want 100", got)
	}
}

// A server that refuses to start on a bad config must not touch the GC.
func TestGCPercentNegativeRefusedAtStart756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	s := New(Config{Addr: "127.0.0.1:0", Engine: Std, GCPercent: -1})
	if err := s.Start(); err == nil {
		t.Fatal("Start with GCPercent -1 must fail")
	}
	if got := currentGC(); got != 100 {
		t.Fatalf("a refused start changed the GC target: got %d, want 100", got)
	}
}

func TestGCPercentResourcesZeroValue756(t *testing.T) {
	if got := (resource.Resources{}).GCPercent; got != 0 {
		t.Fatalf("Resources zero value GCPercent = %d, want 0 (off)", got)
	}
}

// A start that fails to bind has no Shutdown to come, yet the GC target must
// still be back where it was once Start returns.
func TestGCPercentRestoredWhenListenFails756(t *testing.T) {
	restoreGC(t)
	debug.SetGCPercent(100)
	hold := New(Config{Addr: "127.0.0.1:0", Engine: Std})
	hold.GET("/", func(c *Context) error { return c.String(200, "ok") })
	go func() { _ = hold.Start() }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for addr == "" {
		if time.Now().After(deadline) {
			t.Fatal("holder server did not start")
		}
		if a := hold.Addr(); a != nil {
			addr = a.String()
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hold.Shutdown(ctx)
	}()
	s := New(Config{Addr: addr, Engine: Std, GCPercent: 400})
	if err := s.Start(); err == nil {
		t.Fatal("Start on an address already in use must fail")
	}
	if got := currentGC(); got != 100 {
		t.Fatalf("a failed Start must put the GC target back without a Shutdown: got %d, want 100", got)
	}
}

// ---- from maxconns_wiring_test.go ----

// Config.MaxConns reaches the engines as the user's value and nothing else:
// unset is no limit. resource.Resources.Resolve() has a
// default of 65536 for MaxConns, which is a sizing figure and not a limit; the
// engines read Resources.MaxConns, so it must stay 0 for a server that set none.
func TestMaxConnsWiring(t *testing.T) {
	rc := Config{}.toResourceConfig().WithDefaults()
	if rc.Resources.MaxConns != 0 || rc.ConnLimit() != nil {
		t.Errorf("an unset Config builds a limit: Resources.MaxConns=%d", rc.Resources.MaxConns)
	}
	if got := rc.Resources.Resolve().MaxConns; got != 65536 {
		t.Errorf("PREMISE: Resolve().MaxConns = %d for an unset MaxConns; the trap this test guards moved", got)
	}
	rc = Config{MaxConns: 1234}.toResourceConfig().WithDefaults()
	if l := rc.ConnLimit(); l == nil || l.Max() != 1234 {
		t.Errorf("MaxConns 1234 builds %v", l)
	}
}

// ---- from negative_resource_start_test.go ----

// A negative Workers, BufferSize, SocketRecvBuf, SocketSendBuf or MaxConns is
// refused by Start. The conversion to the engine configuration used to drop it
// behind a "> 0" guard, so it read as unset and the engine default applied.

func TestStartRefusesNegativeResourceFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"Workers -1", Config{Workers: -1}, "workers must be >= 2 if set, got -1"},
		{"Workers -8", Config{Workers: -8}, "workers must be >= 2 if set, got -8"},
		{"BufferSize -1", Config{BufferSize: -1}, "bufferSize must be >= 4096 if set, got -1"},
		{"SocketRecvBuf -1", Config{SocketRecvBuf: -1}, "socketRecvBuf must be >= 0 (0 = OS default), got -1"},
		{"SocketSendBuf -4096", Config{SocketSendBuf: -4096}, "socketSendBuf must be >= 0 (0 = OS default), got -4096"},
		{"MaxConns -1", Config{MaxConns: -1}, "maxConns must be >= 0 (0 = unlimited), got -1"},
		{"MaxConns -1000", Config{MaxConns: -1000}, "maxConns must be >= 0 (0 = unlimited), got -1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Engine = Std
			tc.cfg.Addr = "127.0.0.1:0"
			s := New(tc.cfg)
			_, err := s.prepare()
			if err == nil {
				t.Fatal("the server was prepared")
			}
			if !strings.HasPrefix(err.Error(), "config validation: ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want config validation naming %q", err, tc.want)
			}
		})
	}
}

func TestZeroAndPositiveResourceFieldsAreAccepted(t *testing.T) {
	for _, c := range []Config{
		{},
		{Workers: 2, BufferSize: 4096, SocketRecvBuf: 1 << 16, SocketSendBuf: 1 << 16, MaxConns: 1},
	} {
		rc := c.toResourceConfig().WithDefaults()
		if errs := rc.Validate(); len(errs) != 0 {
			t.Errorf("%+v refused: %v", c, errs)
		}
	}
	rc := Config{Workers: 3, BufferSize: 8192, SocketRecvBuf: 5, SocketSendBuf: 6, MaxConns: 7}.toResourceConfig()
	if r := rc.Resources; r.Workers != 3 || r.BufferSize != 8192 || r.SocketRecv != 5 || r.SocketSend != 6 || r.MaxConns != 7 {
		t.Errorf("positive values changed in the conversion: %+v", r)
	}
}

// ---- from negative_sentinel_start_test.go ----

// Start refuses a timeout or size below -1 with a config validation error that
// names the field, and still takes -1 (no timeout, unlimited). The check is made
// before an engine is chosen, so the std engine refuses too.

func TestStartRefusesValuesBelowMinusOne(t *testing.T) {
	for _, tc := range []struct {
		field string
		cfg   Config
		want  string
	}{
		{"ReadTimeout -2ns", Config{ReadTimeout: -2}, "readTimeout must be >= -1, got -2ns"},
		{"ReadTimeout -5s", Config{ReadTimeout: -5 * time.Second}, "readTimeout must be >= -1, got -5s"},
		{"ReadHeaderTimeout -2ns", Config{ReadHeaderTimeout: -2}, "readHeaderTimeout must be >= -1, got -2ns"},
		{"ReadHeaderTimeout -5s", Config{ReadHeaderTimeout: -5 * time.Second}, "readHeaderTimeout must be >= -1, got -5s"},
		{"WriteTimeout -2ns", Config{WriteTimeout: -2}, "writeTimeout must be >= -1, got -2ns"},
		{"WriteTimeout -5s", Config{WriteTimeout: -5 * time.Second}, "writeTimeout must be >= -1, got -5s"},
		{"IdleTimeout -2ns", Config{IdleTimeout: -2}, "idleTimeout must be >= -1, got -2ns"},
		{"IdleTimeout -5s", Config{IdleTimeout: -5 * time.Second}, "idleTimeout must be >= -1, got -5s"},
		{"MaxRequestBodySize -2", Config{MaxRequestBodySize: -2}, "maxRequestBodySize must be >= -1, got -2"},
		{"MaxRequestBodySize min", Config{MaxRequestBodySize: math.MinInt64}, "maxRequestBodySize must be >= -1, got -9223372036854775808"},
		{"MaxFormSize -2", Config{MaxFormSize: -2}, "maxFormSize must be >= -1, got -2"},
		{"MaxFormSize -1 MiB", Config{MaxFormSize: -1 << 20}, "maxFormSize must be >= -1, got -1048576"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			tc.cfg.Engine = Std
			tc.cfg.Addr = "127.0.0.1:0"
			s := New(tc.cfg)
			_, err := s.prepare()
			if err == nil {
				t.Fatal("the server was prepared")
			}
			if !strings.HasPrefix(err.Error(), "config validation: ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want config validation naming %q", err, tc.want)
			}
		})
	}
}

// The message of a Config that sets all of them lists each field once.
func TestStartListsEveryRefusedField(t *testing.T) {
	s := New(Config{
		Engine: Std, Addr: "127.0.0.1:0",
		ReadTimeout: -5 * time.Second, ReadHeaderTimeout: -5 * time.Second,
		WriteTimeout: -5 * time.Second, IdleTimeout: -5 * time.Second,
		MaxRequestBodySize: -5, MaxFormSize: -5,
	})
	_, err := s.prepare()
	if err == nil {
		t.Fatal("the server was prepared")
	}
	for _, name := range []string{"readTimeout", "readHeaderTimeout", "writeTimeout", "idleTimeout", "maxRequestBodySize", "maxFormSize"} {
		if n := strings.Count(err.Error(), name+" must be >= -1"); n != 1 {
			t.Errorf("%s appears %d times in %q, want once", name, n, err)
		}
	}
}

// -1 is accepted for each field and resolves as before: no timeout (0 in the
// resolved config), no body limit.
func TestMinusOneIsAcceptedAndMeansNone(t *testing.T) {
	c := Config{
		ReadTimeout: -1, ReadHeaderTimeout: -1, WriteTimeout: -1, IdleTimeout: -1,
		MaxRequestBodySize: -1, MaxFormSize: -1,
	}
	rc := c.toResourceConfig().WithDefaults()
	if errs := append(rc.Validate(), c.validateOwnFields()...); len(errs) != 0 {
		t.Fatalf("-1 refused: %v", errs)
	}
	if rc.ReadTimeout != 0 || rc.ReadHeaderTimeout != 0 || rc.WriteTimeout != 0 || rc.IdleTimeout != 0 {
		t.Errorf("-1 timeouts resolve to %v %v %v %v, want all 0 (none)", rc.ReadTimeout, rc.ReadHeaderTimeout, rc.WriteTimeout, rc.IdleTimeout)
	}
	if rc.MaxRequestBodySize != 0 {
		t.Errorf("MaxRequestBodySize -1 resolves to %d, want 0 (unlimited)", rc.MaxRequestBodySize)
	}
}

// Zero and ordinary values are accepted and keep their meaning.
func TestZeroAndPositiveValuesAreAccepted(t *testing.T) {
	for _, c := range []Config{
		{},
		{ReadTimeout: time.Second, ReadHeaderTimeout: time.Second, WriteTimeout: time.Second, IdleTimeout: time.Second, MaxRequestBodySize: 1 << 20, MaxFormSize: 1 << 20},
	} {
		rc := c.toResourceConfig().WithDefaults()
		if errs := append(rc.Validate(), c.validateOwnFields()...); len(errs) != 0 {
			t.Errorf("%+v refused: %v", c, errs)
		}
	}
}
