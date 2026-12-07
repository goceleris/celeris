package celeris

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
)

// DIAGNOSTIC, harness side only (throwaway branches ab/ws-yield-gate-*, never for main), the companion of CELERIS_DIAG_BURN (diag_burn.go): CELERIS_DIAG_CHURN=N starts N PAIRS of goroutines at server
// start, each pair passing one token back and forth over two unbuffered channels for the life of the process. In every pair exactly one goroutine is runnable at a time and each is runnable for
// microseconds before it blocks on the channel, so the pair is never CPU-bound for long: the stand-in for goroutines that are active through I/O, handlers on Async routes, database calls and
// application goroutines, as opposed to the spinners of CELERIS_DIAG_BURN. Unset, empty, 0 or invalid: nothing starts. It touches no function of the HTTP or WebSocket paths.
var diagChurnOnce sync.Once

func startDiagChurn() {
	diagChurnOnce.Do(func() {
		n, _ := strconv.Atoi(os.Getenv("CELERIS_DIAG_CHURN"))
		if n <= 0 {
			return
		}
		fmt.Fprintf(os.Stderr, "[diag-churn] started %d pairs (GOMAXPROCS %d)\n", n, runtime.GOMAXPROCS(0)) // proof in server.log that the churn ran
		for range n {
			ping, pong := make(chan struct{}), make(chan struct{})
			go func() { // sends the token, then waits for it to come back
				for {
					ping <- struct{}{}
					<-pong
				}
			}()
			go func() { // receives the token and sends it back
				for {
					<-ping
					pong <- struct{}{}
				}
			}()
		}
	})
}
