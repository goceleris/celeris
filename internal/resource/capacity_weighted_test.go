package resource

import (
	"testing"

	"github.com/goceleris/celeris/internal/engine"
)

// CapacityWeighted is what keeps the weighting of new connections off every
// start whose SO_REUSEPORT group may hold listeners that are not the
// engine's: the caller's ReusePort (a hand-off from a process that still
// listens sets it too, server.go prepareWithListener) turns it off, except on
// the adaptive engine's sub-engines, which carry a ReusePort of their own for
// the switch and are told by DisableCapacityWeighting.
func TestCapacityWeighted(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want bool
	}{
		{"default", Config{Engine: engine.Epoll}, true},
		{"io_uring", Config{Engine: engine.IOUring}, true},
		{"ReusePort", Config{Engine: engine.Epoll, ReusePort: true}, false},
		{"ReusePort, io_uring", Config{Engine: engine.IOUring, ReusePort: true}, false},
		{"disabled", Config{Engine: engine.Epoll, DisableCapacityWeighting: true}, false},
		{"adaptive sub-engine with its own ReusePort", Config{Engine: engine.Adaptive, ReusePort: true}, true},
		{"adaptive sub-engine, the caller's ReusePort", Config{Engine: engine.Adaptive, ReusePort: true, DisableCapacityWeighting: true}, false},
	} {
		if got := tc.cfg.CapacityWeighted(); got != tc.want {
			t.Errorf("%s: CapacityWeighted() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
