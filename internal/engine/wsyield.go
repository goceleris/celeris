package engine

import "os"

// WSYieldEnv is the environment switch for the event loops' websocket yield
// (an experiment, off by default): with it set to 1, an epoll loop or io_uring
// worker that handed at least one websocket frame to its reader in a batch
// calls runtime.Gosched once, just before it waits again, so the processor and
// run queue it holds go to another thread at once instead of staying with a
// thread that is about to sleep in the kernel.
const WSYieldEnv = "CELERIS_WS_YIELD"

// ParseWSYield reports whether v turns the websocket yield on. Only "1" does:
// unset, "0", empty and anything else mean off, so a typo cannot switch the
// experiment on.
func ParseWSYield(v string) bool { return v == "1" }

// WSYieldFromEnv is ParseWSYield of the environment switch. The loops call it
// once, when they are created, and keep the answer in a bool.
func WSYieldFromEnv() bool { return ParseWSYield(os.Getenv(WSYieldEnv)) }
