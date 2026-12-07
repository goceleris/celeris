package celeris

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
)

// DIAGNOSTIC, harness side only (throwaway branch ab/ws-yield-burn-*, never for main): CELERIS_DIAG_BURN=N starts N goroutines at server start that spin on the CPU and never block,
// so they compete with the event loops and the readers inside the Go scheduler (a stand-in for handlers that use CPU). Unset, empty, 0 or invalid: nothing starts.
var (
	diagBurnOnce sync.Once
	diagBurnSink atomic.Uint64 // keeps the spin loop from being optimised away
)

func startDiagBurn() {
	diagBurnOnce.Do(func() {
		n, _ := strconv.Atoi(os.Getenv("CELERIS_DIAG_BURN"))
		if n > 0 {
			fmt.Fprintf(os.Stderr, "[diag-burn] started %d spinning goroutines (GOMAXPROCS %d)\n", n, runtime.GOMAXPROCS(0)) // proof in server.log that the burn ran
		}
		for range max(n, 0) {
			go func() {
				for x := uint64(0); ; x++ {
					if x&0xfffff == 0 {
						diagBurnSink.Store(x)
					}
				}
			}()
		}
	})
}
