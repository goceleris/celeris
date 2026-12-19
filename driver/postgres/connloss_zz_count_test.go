package postgres

// The last of the connloss files by name: its one test prints the counters of
// the run, always, even when they are zero (celeris#1673). The parallel subtests
// of the connloss tests are complete before their parent test returns, so every
// count is final when this test runs.

import (
	"fmt"
	"os"
	"testing"
)

func TestZZConnLossCounters(t *testing.T) {
	image := os.Getenv("ImageVersion")
	if image == "" {
		image = "unknown"
	}
	c := &connlossCount
	// Printed to the standard output, not through t.Log, so that it is one line
	// that starts at the start of its line in the log of `go test -v`.
	fmt.Printf("\nCONNLOSS COUNT image=%s driver_calls=%d driver_hangs=%d shadow_conns=%d shadow_misses=%d repaired=%d\n",
		image, c.driverCalls.Load(), c.driverHangs.Load(), c.shadowConns.Load(), c.shadowMisses.Load(), c.repaired.Load())
	// The replay clients, on a line of their own so that the line above keeps its
	// fields. piece: the driver's exact bytes and read pattern; whole: the same bytes,
	// the reply read with no deadline but the bound.
	fmt.Printf("CONNLOSS REPLAY image=%s replay_piece_conns=%d replay_piece_misses=%d replay_whole_conns=%d replay_whole_misses=%d replay_setup_errs=%d\n",
		image, c.replayPieceConns.Load(), c.replayPieceMisses.Load(), c.replayWholeConns.Load(), c.replayWholeMisses.Load(), c.replaySetupErrs.Load())
}
