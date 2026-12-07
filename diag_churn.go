package celeris

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"
)

// DIAGNOSTIC, harness side only (throwaway branches ab/ws-yield-gate-*, never for main), the companion of CELERIS_DIAG_BURN (diag_burn.go): CELERIS_DIAG_CHURN=N starts N PAIRS of goroutines at server
// start, each pair passing one token back and forth over two unbuffered channels for the life of the process. In every pair exactly one goroutine is runnable at a time and each is runnable for
// microseconds before it blocks on the channel, so the pair is never CPU-bound for long: the stand-in for goroutines that are active through I/O, handlers on Async routes, database calls and
// application goroutines, as opposed to the spinners of CELERIS_DIAG_BURN. The pairs start diagChurnDelay (3 s) after the hook, from a goroutine that first sleeps. Unset, empty, 0 or invalid: nothing starts. It touches no function of the HTTP or WebSocket paths.
var diagChurnOnce sync.Once

// diagChurnDelay is how long after the hook runs (process start, in doPrepare) the pairs start: the listener binds in milliseconds and the runner's TCP wait is up to 10 s, so a start-up
// swamped by hundreds of always-runnable goroutines (churn512 took 1.8 to 2.1 s to answer its first request on a 10-core laptop) cannot fail to bind; the warm-up of profile=fast is 10 s,
// so the churn is running well before the measured window.
const diagChurnDelay = 3 * time.Second

func startDiagChurn() {
	diagChurnOnce.Do(func() {
		n, _ := strconv.Atoi(os.Getenv("CELERIS_DIAG_CHURN"))
		if n <= 0 {
			return
		}
		go func() {
			time.Sleep(diagChurnDelay)
			fmt.Fprintf(os.Stderr, "[diag-churn] started %d pairs (%d s after start)\n", n, int(diagChurnDelay/time.Second)) // proof in server.log that the churn ran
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
		}()
	})
}
