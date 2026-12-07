//go:build linux

package websocket

import (
	"testing"

	"github.com/goceleris/celeris"
)

func TestConcurrentWritersNative(t *testing.T) {
	for _, kind := range engineKinds(t) {
		for _, m := range cwModes() {
			t.Run(kind.String()+"/"+m.name, func(t *testing.T) {
				cwServe(t, func(tb testing.TB, cfg Config) (string, func()) {
					a, sd, _ := startNativeServerCfg(tb, celeris.Config{Engine: kind}, cfg)
					return a, sd
				}, m)
			})
		}
	}
}
