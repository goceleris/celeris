//go:build linux && (amd64 || arm64)

package iouring

import (
	"reflect"
	"testing"
)

// workerMainSize is the size of Worker in main (v1.6.0), and workerMainOffsets the
// offset of each of its fields there, on the 64-bit platforms the engine runs on
// (amd64 and arm64 lay it out alike). New fields go after workerMainSize.
//
// Why a test: there is one Worker per worker, and the fields every request
// touches (reqBatch, bytesReadBatch, the recv and send bookkeeping and the rest)
// sit on cache lines that the order of the fields chose. A field inserted in the middle of
// Worker, or in resource.Config (which Worker embeds by value as cfg), moves every
// field after it, and which fields share a 64-byte line changes while no
// instruction does. That happened once with the connection limit and was found
// only by a layout dump made by hand.
//
// What the test accepts: a field of the table at its offset, and a new field at
// or after workerMainSize (the end of the struct). Nothing else.
//
// To change this on purpose (a field removed, or one placed in the middle for a
// measured reason): run the test, copy the table it logs into this file, and say
// in the commit why the new placement is better. Keep what the request path
// reads together on its lines, and what only accept, close and shutdown read
// after it.
const workerMainSize = 1696

var workerMainOffsets = []struct {
	name   string
	offset uintptr
}{
	{"id", 0},
	{"cpuID", 8},
	{"ring", 16},
	{"listenFD", 24},
	{"tier", 32},
	{"fixedFiles", 48},
	{"sqpoll", 49},
	{"sendZC", 50},
	{"async", 51},
	{"multishotRecv", 52},
	{"h1Only", 53},
	{"asyncWG", 56},
	{"conns", 72},
	{"connCount", 96},
	{"maxFD", 104},
	{"liveConns", 112},
	{"sweepH", 136},
	{"sweepCnt", 144},
	{"sweepNext", 152},
	{"sweepIvl", 160},
	{"sweepCursor", 168},
	{"sweepDormant", 176},
	{"sweepArrived", 177},
	{"cycleMoved", 184},
	{"cycleTransient", 192},
	{"cycleRes", 200},
	{"sweepPub", 240},
	{"handler", 280},
	{"resolved", 296},
	{"sockOpts", 368},
	{"runCtx", 400},
	{"bufRing", 416},
	{"logger", 424},
	{"cfg", 432},
	{"ready", 664},
	{"acceptPaused", 672},
	{"acceptRearmPending", 680},
	{"h2PollRearmPending", 681},
	{"wake", 688},
	{"wakeMu", 696},
	{"suspended", 704},
	{"listenFDClosed", 708},
	{"lingerUntil", 712},
	{"deferCapable", 720},
	{"exited", 724},
	{"pause", 728},
	{"reqCount", 736},
	{"activeConns", 744},
	{"errs", 752},
	{"asyncPromoted", 760},
	{"acceptCount", 768},
	{"closeCount", 776},
	{"bytesRead", 784},
	{"bytesWritten", 792},
	{"transplantCount", 800},
	{"transplantDetached", 808},
	{"transplantSlotOccupied", 816},
	{"closeMissingConnState", 824},
	{"transplantHandoffRefused", 832},
	{"transplantAdoptRefused", 840},
	{"handoffLoss", 848},
	{"recvArm", 856},
	{"zc", 864},
	{"reqBatch", 872},
	{"bytesReadBatch", 880},
	{"bytesWrittenBatch", 888},
	{"ringBytesBatch", 896},
	{"linkArmBatch", 904},
	{"tickCounter", 912},
	{"cachedNow", 920},
	{"iterCount", 928},
	{"dirtySendGiveUps", 936},
	{"sendWatch", 944},
	{"remainderWatch", 945},
	{"remainderN", 952},
	{"sweepMarks", 960},
	{"lastSweep", 968},
	{"nextDue", 976},
	{"sweepTickAt", 984},
	{"sweepTickArmed", 992},
	{"sweepTickFired", 993},
	{"sweepTickBroken", 994},
	{"sweepTickSpec", 1000},
	{"lastStallLook", 1016},
	{"pendingRelease", 1024},
	{"cancelSQEFull", 1048},
	{"hijackSubmit", 1056},
	{"closeFDOwed", 1064},
	{"closeFDDeferredBatch", 1072},
	{"closedOps", 1080},
	{"zcHolds", 1088},
	{"zcHoldCount", 1096},
	{"zcHoldBytes", 1104},
	{"shutdownDrainStart", 1112},
	{"draining", 1120},
	{"refuseRecv", 1121},
	{"unreadMarked", 1122},
	{"gateSwept", 1123},
	{"drainBudget", 1128},
	{"h2DrainStart", 1136},
	{"shutdownBegun", 1144},
	{"dirtyHead", 1152},
	{"hasBufReturns", 1160},
	{"sendsPending", 1161},
	{"wsPending", 1162},
	{"wsBackoff", 1164},
	{"h2Conns", 1168},
	{"wakeFD", 1192},
	{"h2PollArmed", 1200},
	{"h2cfg", 1208},
	{"loopSlot", 1280},
	{"emptyIters", 1288},
	{"detachQueue", 1296},
	{"detachQMu", 1320},
	{"detachQSpare", 1328},
	{"detachQPending", 1352},
	{"detachedCount", 1360},
	{"detachedConns", 1368},
	{"detachWindowCloses", 1376},
	{"connsMu", 1384},
	{"driverConns", 1392},
	{"driverMu", 1400},
	{"hasDriverConns", 1424},
	{"driverActionQueue", 1432},
	{"driverActionSpare", 1456},
	{"driverActionMu", 1480},
	{"driverActionPending", 1488},
	{"adoptClosed", 1492},
	{"driversClosed", 1493},
	{"driverClosers", 1496},
	{"closeSem", 1512},
	{"closeFn", 1520},
	{"waitClosesHook", 1528},
	{"shutdownDriverHold", 1536},
	{"reapRetry", 1560},
	{"reapRetrySpare", 1584},
	{"asyncCancelFlags", 1608},
	{"closingFD", 1612},
	{"dupFD", 1616},
	{"transplant", 1624},
	{"listenAddr", 1632},
	{"ringWaitRetries", 1648},
	{"ringWaitWarned", 1656},
	{"producersStopNext", 1664},
	{"ringWaitRunStart", 1672},
	{"ringWaitRunLast", 1680},
	{"ringWaitRunTick", 1688},
}

func TestWorkerFieldOffsetsAreMains(t *testing.T) {
	typ := reflect.TypeFor[Worker]()
	known := make(map[string]bool, len(workerMainOffsets))
	var moved []string
	for _, w := range workerMainOffsets {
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
		if f := typ.Field(i); !known[f.Name] && f.Offset < workerMainSize {
			moved = append(moved, f.Name+" (new, and not at the end of the struct)")
		}
	}
	if len(moved) > 0 {
		t.Errorf("Worker no longer has main's field offsets: %d fields differ, the first %v", len(moved), moved[:min(len(moved), 8)])
		for i := range typ.NumField() {
			f := typ.Field(i)
			t.Logf("\t{%q, %d},", f.Name, f.Offset)
		}
	}
	// The allocation: the object and the runtime's 8-byte header stay in the
	// 1792-byte size class main has them in; a larger class is another
	// allocation size and another alignment for every field.
	if sz := typ.Size() + 8; sz > 1792 {
		t.Errorf("Worker is %d bytes (%d with the allocator header), over the 1792-byte size class it has in main", typ.Size(), sz)
	}
}
