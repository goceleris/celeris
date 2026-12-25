//go:build linux && (amd64 || arm64)

package epoll

import (
	"reflect"
	"testing"
)

// loopMainSize is the size of Loop in main (v1.6.0), and loopMainOffsets the
// offset of each of its fields there, on the 64-bit platforms the engine runs on
// (amd64 and arm64 lay it out alike). New fields go after loopMainSize.
//
// Why a test: there is one Loop per loop, and the fields every request
// touches (reqBatch, bytesReadBatch, cachedNow, events, conns, dirtyHead and the rest)
// sit on cache lines that the order of the fields chose. A field inserted in the middle of
// Loop, or in resource.Config (which Loop embeds by value as cfg), moves every
// field after it, and which fields share a 64-byte line changes while no
// instruction does. That happened once with the connection limit and was found
// only by a layout dump made by hand.
//
// What the test accepts: a field of the table at its offset, and a new field at
// or after loopMainSize (the end of the struct). Nothing else.
//
// To change this on purpose (a field removed, or one placed in the middle for a
// measured reason): run the test, copy the table it logs into this file, and say
// in the commit why the new placement is better. Keep what the request path
// reads together on its lines, and what only accept, close and shutdown read
// after it.
const loopMainSize = 1544

var loopMainOffsets = []struct {
	name   string
	offset uintptr
}{
	{"id", 0},
	{"cpuID", 8},
	{"epollFD", 16},
	{"listenFD", 24},
	{"wakeFD", 32},
	{"timerFD", 40},
	{"events", 48},
	{"conns", 72},
	{"connCount", 96},
	{"maxFD", 104},
	{"liveConns", 112},
	{"listenHot", 136},
	{"handler", 144},
	{"resolved", 160},
	{"sockOpts", 232},
	{"cfg", 264},
	{"logger", 496},
	{"ready", 504},
	{"acceptPaused", 512},
	{"wake", 520},
	{"wakeMu", 528},
	{"suspended", 536},
	{"listenFDClosed", 540},
	{"lingerUntil", 544},
	{"deferCapable", 552},
	{"exited", 556},
	{"pause", 560},
	{"reqCount", 568},
	{"activeConns", 576},
	{"errs", 584},
	{"asyncPromoted", 592},
	{"acceptCount", 600},
	{"closeCount", 608},
	{"bytesRead", 616},
	{"bytesWritten", 624},
	{"reqBatch", 632},
	{"bytesReadBatch", 640},
	{"bytesWrittenBatch", 648},
	{"tickCounter", 656},
	{"consecutiveEmpty", 660},
	{"cachedNow", 664},
	{"lastSweep", 672},
	{"nextDue", 680},
	{"transplantAdopted", 688},
	{"transplantDetached", 696},
	{"transplantSlotOccupied", 704},
	{"transplantHandoffRefused", 712},
	{"transplantDrainStopped", 720},
	{"transplantStranded", 728},
	{"transplantAdoptRefused", 736},
	{"runCtx", 744},
	{"drainBudget", 760},
	{"shutdownBegun", 768},
	{"h2DrainStart", 776},
	{"refuseRecv", 800},
	{"producersStopNext", 808},
	{"h1InProgressNext", 816},
	{"h1InProgressAsked", 824},
	{"transplantInFlight", 832},
	{"sweepTS", 840},
	{"sweepCnt", 848},
	{"sweepNext", 856},
	{"sweepIvl", 864},
	{"sweepCursor", 872},
	{"sweepDormant", 880},
	{"sweepArrived", 881},
	{"cycleMoved", 888},
	{"cycleTransient", 896},
	{"cycleRes", 904},
	{"sweepPub", 944},
	{"xferAskMu", 984},
	{"xferAskQ", 992},
	{"xferAskSpare", 1016},
	{"xferAskDrain", 1040},
	{"xferAskPending", 1064},
	{"fdCapDrops", 1072},
	{"fdCapWarned", 1080},
	{"dirtyHead", 1088},
	{"h2Conns", 1096},
	{"h2cfg", 1120},
	{"loopSlot", 1192},
	{"detachQueue", 1200},
	{"detachQMu", 1224},
	{"detachQSpare", 1232},
	{"detachQPending", 1256},
	{"detachedCount", 1264},
	{"adoptQueue", 1272},
	{"adoptQMu", 1296},
	{"adoptQSpare", 1304},
	{"adoptQPending", 1328},
	{"adoptQClosed", 1332},
	{"asyncWG", 1336},
	{"driverConns", 1352},
	{"driverMu", 1360},
	{"driverGen", 1384},
	{"httpGen", 1388},
	{"hasDriverConns", 1392},
	{"driverReadBuf", 1400},
	{"readYielded", 1424},
	{"driverReadQ", 1432},
	{"driverReadQNext", 1456},
	{"ctlMu", 1480},
	{"ctlClosed", 1504},
	{"async", 1505},
	{"transplant", 1512},
	{"listenAddr", 1520},
	{"ackedProbe", 1536},
}

func TestLoopFieldOffsetsAreMains(t *testing.T) {
	typ := reflect.TypeFor[Loop]()
	known := make(map[string]bool, len(loopMainOffsets))
	var moved []string
	for _, w := range loopMainOffsets {
		known[w.name] = true
		f, ok := typ.FieldByName(w.name)
		switch {
		case !ok:
			moved = append(moved, w.name+" (removed or renamed)")
		case f.Offset != w.offset:
			moved = append(moved, w.name+" (offset moved)")
		}
	}
	for i := range typ.NumField() {
		if f := typ.Field(i); !known[f.Name] && f.Offset < loopMainSize {
			moved = append(moved, f.Name+" (new, and not at the end of the struct)")
		}
	}
	if len(moved) > 0 {
		t.Errorf("Loop no longer has main's field offsets: %d fields differ, the first %v", len(moved), moved[:min(len(moved), 8)])
		for i := range typ.NumField() {
			f := typ.Field(i)
			t.Logf("\t{%q, %d},", f.Name, f.Offset)
		}
	}
	// The allocation: the object and the runtime's 8-byte header stay in the
	// 1792-byte size class main has them in; a larger class is another
	// allocation size and another alignment for every field.
	if sz := typ.Size() + 8; sz > 1792 {
		t.Errorf("Loop is %d bytes (%d with the allocator header), over the 1792-byte size class it has in main", typ.Size(), sz)
	}
}

// TestResumeFieldsAreAtTheEnd logs the layout of the fields this series added
// (the layout diff against main: every field of main's table keeps its offset,
// TestLoopFieldOffsetsAreMains) and holds them at or after main's size.
func TestResumeFieldsAreAtTheEnd(t *testing.T) {
	typ := reflect.TypeFor[Loop]()
	t.Logf("Loop size %d (main %d)", typ.Size(), loopMainSize)
	for _, n := range []string{"prebound", "listenFails", "listenRetryAt"} {
		f, ok := typ.FieldByName(n)
		if !ok {
			t.Fatalf("no field %s", n)
		}
		t.Logf("Loop.%s offset %d size %d", n, f.Offset, f.Type.Size())
		if f.Offset < loopMainSize {
			t.Errorf("Loop.%s is at %d, inside main's %d bytes", n, f.Offset, loopMainSize)
		}
	}
}
