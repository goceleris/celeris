//go:build linux

package iouring

import (
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// TestNewRefusesWorkersOneWithTheTextTheHelpersFailOn656 ties the helpers'
// reading of a config validation error to the engine's own: New with
// Workers 1, a Config it refuses before it looks at the kernel, returns an
// error that isConfigValidation reads and skipHost, skipOrFail656's check
// included, turns into a failure. It runs wherever the package does, on a host
// with io_uring or without.
func TestNewRefusesWorkersOneWithTheTextTheHelpersFailOn656(t *testing.T) {
	_, err := New(resource.Config{
		Addr:      "127.0.0.1:0",
		Engine:    engine.IOUring,
		Protocol:  engine.HTTP1,
		Resources: resource.Resources{Workers: 1},
	}, respondingHandler{})
	if err == nil {
		t.Fatal("New accepted Workers 1")
	}
	if !isConfigValidation(err) {
		t.Fatalf("New's refusal of Workers 1 is %q: isConfigValidation does not read it, and the helpers would skip on it", err)
	}
	r := endOf(func(tb testing.TB) { failOnConfigValidation(tb, "New: %v", err) })
	if !r.fatal {
		t.Fatalf("failOnConfigValidation did not fail on %q", err)
	}
}
