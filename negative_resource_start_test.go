package celeris

import (
	"strings"
	"testing"
)

// A negative Workers, BufferSize, SocketRecvBuf, SocketSendBuf or MaxConns is
// refused by Start. The conversion to the engine configuration used to drop it
// behind a "> 0" guard, so it read as unset and the engine default applied.

func TestStartRefusesNegativeResourceFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"Workers -1", Config{Workers: -1}, "workers must be >= 2 if set, got -1"},
		{"Workers -8", Config{Workers: -8}, "workers must be >= 2 if set, got -8"},
		{"BufferSize -1", Config{BufferSize: -1}, "bufferSize must be >= 4096 if set, got -1"},
		{"SocketRecvBuf -1", Config{SocketRecvBuf: -1}, "socketRecvBuf must be >= 0 (0 = OS default), got -1"},
		{"SocketSendBuf -4096", Config{SocketSendBuf: -4096}, "socketSendBuf must be >= 0 (0 = OS default), got -4096"},
		{"MaxConns -1", Config{MaxConns: -1}, "maxConns must be >= 0 (0 = unlimited), got -1"},
		{"MaxConns -1000", Config{MaxConns: -1000}, "maxConns must be >= 0 (0 = unlimited), got -1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Engine = Std
			tc.cfg.Addr = "127.0.0.1:0"
			s := New(tc.cfg)
			_, err := s.prepare()
			if err == nil {
				t.Fatal("the server was prepared")
			}
			if !strings.HasPrefix(err.Error(), "config validation: ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want config validation naming %q", err, tc.want)
			}
		})
	}
}

func TestZeroAndPositiveResourceFieldsAreAccepted(t *testing.T) {
	for _, c := range []Config{
		{},
		{Workers: 2, BufferSize: 4096, SocketRecvBuf: 1 << 16, SocketSendBuf: 1 << 16, MaxConns: 1},
	} {
		rc := c.toResourceConfig().WithDefaults()
		if errs := rc.Validate(); len(errs) != 0 {
			t.Errorf("%+v refused: %v", c, errs)
		}
	}
	rc := Config{Workers: 3, BufferSize: 8192, SocketRecvBuf: 5, SocketSendBuf: 6, MaxConns: 7}.toResourceConfig()
	if r := rc.Resources; r.Workers != 3 || r.BufferSize != 8192 || r.SocketRecv != 5 || r.SocketSend != 6 || r.MaxConns != 7 {
		t.Errorf("positive values changed in the conversion: %+v", r)
	}
}
