//go:build yieldoff

package engine

// WSYieldAsk is false in a build made with -tags yieldoff: the frame tracker
// runs and the loops never yield. See wsyield_ask.go for the matching "on"
// build (-tags yieldnop).
const WSYieldAsk = false
