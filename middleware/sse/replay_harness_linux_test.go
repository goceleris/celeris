//go:build linux

package sse_test

import (
	"testing"

	"github.com/goceleris/celeris"
)

// replayCell is one engine and transport of the replay engine matrix.
type replayCell struct {
	name   string
	engine celeris.EngineType
	async  bool
	h2c    bool
}

// replayCells is every cell the SSE tests of this package run on: std, epoll
// and io_uring (where it works) and Adaptive, over HTTP/1.1 and h2c.
func replayCells(t *testing.T) []replayCell {
	t.Helper()
	var cells []replayCell
	for _, c := range sseDisconnectCells(t) {
		cells = append(cells, replayCell(c))
	}
	return append(cells,
		replayCell{"std/h2c", celeris.Std, true, true},
		replayCell{"adaptive/async", celeris.Adaptive, true, false},
		replayCell{"adaptive/h2c", celeris.Adaptive, true, true},
	)
}

func startReplayServer(t *testing.T, c replayCell, h celeris.HandlerFunc) (string, func()) {
	t.Helper()
	return startSSEServer(t, c.engine, c.async, c.h2c, h)
}
