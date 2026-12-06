//go:build amd64 || arm64

package sse

import (
	"testing"
	"unsafe"
)

// A Broker without a replay store must not pay for replay: the fields its
// publish and subscribe paths touch stay where they were before replay existed,
// and the replay fields come after them, so a publish touches the same cache
// lines as before (celeris#1531 did the same for the engine loops). The numbers
// are those of main, on a 64-bit platform: the checks are compile-time, so a
// change of layout fails the build of the tests on amd64 and arm64, and
// TestBrokerLayoutHotFields states them.
var (
	zeroBroker     Broker
	zeroSubscriber brokerSubscriber
)

var (
	_ [0]byte  = [unsafe.Offsetof(zeroBroker.cfg)]byte{}
	_ [24]byte = [unsafe.Offsetof(zeroBroker.mu)]byte{}
	_ [48]byte = [unsafe.Offsetof(zeroBroker.subscribers)]byte{}
	_ [56]byte = [unsafe.Offsetof(zeroBroker.closed)]byte{}
	_ [64]byte = [unsafe.Offsetof(zeroBroker.slowSema)]byte{}
	_ [72]byte = [unsafe.Offsetof(zeroBroker.callbackPanics)]byte{}
	_ [80]byte = [unsafe.Offsetof(zeroBroker.store)]byte{} // the first replay field

	_ [24]byte = [unsafe.Sizeof(zeroBroker.cfg)]byte{} // the three settings BrokerConfig had

	_ [0]byte  = [unsafe.Offsetof(zeroSubscriber.queue)]byte{}
	_ [8]byte  = [unsafe.Offsetof(zeroSubscriber.done)]byte{}
	_ [16]byte = [unsafe.Offsetof(zeroSubscriber.closeOnce)]byte{}
	_ [32]byte = [unsafe.Offsetof(zeroSubscriber.rs)]byte{} // the only new field, the last
	_ [40]byte = [unsafe.Sizeof(zeroSubscriber)]byte{}      // main: 32; the pointer is the difference
)

func TestBrokerLayoutHotFields(t *testing.T) {
	// hasStore shares mu's and subscribers' cache line (bytes 24..63).
	if off := unsafe.Offsetof(zeroBroker.hasStore); off < 24 || off >= 64 {
		t.Fatalf("hasStore at %d, want within bytes 24..63 beside mu and subscribers", off)
	}
	t.Logf("Broker %d bytes (main 80): cfg %d, mu %d, subscribers %d, closed %d, hasStore %d, slowSema %d, callbackPanics %d, store %d",
		unsafe.Sizeof(zeroBroker), unsafe.Offsetof(zeroBroker.cfg), unsafe.Offsetof(zeroBroker.mu), unsafe.Offsetof(zeroBroker.subscribers),
		unsafe.Offsetof(zeroBroker.closed), unsafe.Offsetof(zeroBroker.hasStore), unsafe.Offsetof(zeroBroker.slowSema),
		unsafe.Offsetof(zeroBroker.callbackPanics), unsafe.Offsetof(zeroBroker.store))
	t.Logf("brokerSubscriber %d bytes (main 32): queue %d, done %d, closeOnce %d, rs %d",
		unsafe.Sizeof(zeroSubscriber), unsafe.Offsetof(zeroSubscriber.queue), unsafe.Offsetof(zeroSubscriber.done),
		unsafe.Offsetof(zeroSubscriber.closeOnce), unsafe.Offsetof(zeroSubscriber.rs))
}
