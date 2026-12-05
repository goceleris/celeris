package resource

import (
	"strings"
	"testing"
)

// A negative value of a count or size field is refused by Validate, and 0 (the
// default) and ordinary values are not.
func TestNegativeResourceFieldsAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(r *Resources, n int)
		want string
	}{
		{"workers", func(r *Resources, n int) { r.Workers = n }, "workers must be >= 2 if set, got -3"},
		{"bufferSize", func(r *Resources, n int) { r.BufferSize = n }, "bufferSize must be >= 4096 if set, got -3"},
		{"socketRecvBuf", func(r *Resources, n int) { r.SocketRecv = n }, "socketRecvBuf must be >= 0 (0 = OS default), got -3"},
		{"socketSendBuf", func(r *Resources, n int) { r.SocketSend = n }, "socketSendBuf must be >= 0 (0 = OS default), got -3"},
		{"maxConns", func(r *Resources, n int) { r.MaxConns = n }, "maxConns must be >= 0 (0 = unlimited), got -3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Config
			tc.set(&c.Resources, -3)
			c = c.WithDefaults().WithDefaults()
			var found bool
			for _, err := range c.Validate() {
				if err.Error() == tc.want {
					found = true
				}
			}
			if !found {
				t.Errorf("Validate() = %v, want %q", c.Validate(), tc.want)
			}

			var ok Config
			tc.set(&ok.Resources, 0)
			for _, err := range ok.WithDefaults().Validate() {
				if strings.HasPrefix(err.Error(), tc.name) {
					t.Errorf("0 refused: %v", err)
				}
			}
			var pos Config
			tc.set(&pos.Resources, 1<<16)
			for _, err := range pos.WithDefaults().Validate() {
				if strings.HasPrefix(err.Error(), tc.name) {
					t.Errorf("65536 refused: %v", err)
				}
			}
		})
	}
}
