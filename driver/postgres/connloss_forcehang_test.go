package postgres

// Test-only knobs that make the fake server of the connloss cells hang, to show
// the hang dump and the shadow client on demand (celeris#1673). They are off
// unless the environment variable holds a positive count, and each forced hang is
// bounded: the handler neither replies nor closes for arForceHangFor, and the
// call's own context (5 s, then the 1 s cancel exchange) or the plain client's
// 2 s deadline ends the wait.
//
//	CELERIS_FORCE_HANG=N         the first N replies the DRIVER's server would give hang
//	                             (no reply, no close): the dump must print its block and
//	                             the cell must fail, whatever the socket table says
//	CELERIS_FORCE_SHADOW_HANG=N  the first N replies the PLAIN CLIENT's server would give
//	                             hang: the plain client's read ends by its deadline, one
//	                             miss is counted, and the driver's call is not affected
//
// Example: CELERIS_FORCE_HANG=1 go test -count=1 -run 'TestConnLossPartialReadyIsError/poolDirect/query/ext=false/rst=true/ccPartial' ./driver/postgres

import (
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

const arForceHangFor = 8 * time.Second

var arForceHang, arForceShadowHang atomic.Int32

// arNoHang is the knob of the replay clients' servers: it is never set, so they
// never hang on purpose.
var arNoHang atomic.Int32

func init() {
	for env, knob := range map[string]*atomic.Int32{"CELERIS_FORCE_HANG": &arForceHang, "CELERIS_FORCE_SHADOW_HANG": &arForceShadowHang} {
		if n, err := strconv.Atoi(os.Getenv(env)); err == nil && n > 0 {
			knob.Store(int32(n))
		}
	}
}

// arForceTake reports whether this reply is one of the forced hangs of knob, and
// uses one up.
func arForceTake(knob *atomic.Int32) bool {
	for {
		n := knob.Load()
		if n <= 0 {
			return false
		}
		if knob.CompareAndSwap(n, n-1) {
			return true
		}
	}
}
