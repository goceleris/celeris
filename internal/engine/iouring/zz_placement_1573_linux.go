//go:build linux

package iouring

// Placement control of celeris#1573 (throwaway branch, never merged): a package variable that is
// never true, an init that keeps the pad function reachable so that the linker does not drop it,
// and an empty noinline hook. The pad function (zz_placement_1573_linux_<arch>.go) is sized so that
// this package's text grows by about what the candidate adds to it.
var ctlNever1573 bool

var ctlSink1573 [64]uint64

func init() {
	if ctlNever1573 {
		ctlPad1573(1)
	}
}

// ctlHook1573 is empty on purpose.
//
//go:noinline
func ctlHook1573() {}
