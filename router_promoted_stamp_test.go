package celeris

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// nowNanoWindow is a hook run inside nowNano, which isPromoted calls between
// loading a route's stamp and deleting it: the one place a promotion from
// another loop can land in that window, without a goroutine race to hope for.
// Test-only: a single atomic load per nowNano call in the test binary.
var nowNanoWindow atomic.Pointer[func()]

func init() {
	prev := nowNano
	nowNano = func() int64 {
		if h := nowNanoWindow.Load(); h != nil {
			(*h)()
		}
		return prev()
	}
}

// TestIsPromotedKeepsAPromotionStoredMeanwhile: isPromoted drops an expired
// stamp, and a promotion stored after the stamp was read must survive that.
// A plain Delete erased the fresh stamp, so the route read un-promoted at
// once and every conn following it back to inline (celeris#364) reverted
// early, and a conn could revert twice inside one TTL.
func TestIsPromotedKeepsAPromotionStoredMeanwhile(t *testing.T) {
	now := stubNowNano(t)
	now.Store(1_000_000_000_000)

	s := New(Config{AsyncHandlers: true})
	s.GET("/a", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	s.router.promoteRoute("/a")
	if !s.router.isPromoted("/a") {
		t.Fatal("a route promoted just now must read promoted")
	}

	// Past the TTL: the stamp read below is expired. While isPromoted reads the
	// clock to find that out, the route is promoted again (a slow run on
	// another loop), at the stepped time.
	now.Add(int64(adaptivePromoteTTL) + int64(time.Second))
	var fired atomic.Bool
	hook := func() {
		if fired.CompareAndSwap(false, true) {
			s.router.promoteRoute("/a")
		}
	}
	nowNanoWindow.Store(&hook)
	t.Cleanup(func() { nowNanoWindow.Store(nil) })

	if s.router.isPromoted("/a") {
		t.Fatal("the stamp isPromoted read was past the TTL: it must report un-promoted")
	}
	nowNanoWindow.Store(nil)
	if !fired.Load() {
		t.Fatal("the hook did not run inside isPromoted: the window was not exercised")
	}
	if !s.router.isPromoted("/a") {
		t.Fatal("the promotion stored while isPromoted ran was erased by its delete: the route reads un-promoted")
	}
}

// BenchmarkRouterAdapterRouteAsyncPromoted364 is the per-request cost the conn
// revert adds on a promoted conn (celeris#364): one RouteAsync, which for an
// adaptive route that is promoted reads its stamp and the clock. "explicit" is
// a route marked .Async(), which never reverts and pays the same call.
func BenchmarkRouterAdapterRouteAsyncPromoted364(b *testing.B) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/slow", noopHandler)
	s.GET("/explicit", noopHandler).Async()
	s.router.promoteRoute("/slow")
	a := &routerAdapter{server: s}
	for _, tc := range []struct{ name, target string }{
		{"adaptive_promoted", "/slow"},
		{"explicit", "/explicit"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var r bool
			for i := 0; i < b.N; i++ {
				if i&0xffff == 0 {
					s.router.promoteRoute("/slow") // the real clock runs: keep the stamp inside the TTL
				}
				r = a.RouteAsync("GET", tc.target)
			}
			routeAsyncSink857 = r
		})
	}
}
