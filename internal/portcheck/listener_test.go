package portcheck

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestRefuseUnsupportedListener(t *testing.T) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()

	wrapped := tls.NewListener(tcp, &tls.Config{})
	defer wrapped.Close()

	testCases := []struct {
		desc    string
		ln      net.Listener
		refused bool
	}{
		{desc: "no listener", ln: nil},
		{desc: "a TCP listener", ln: tcp},
		{desc: "a TLS listener", ln: wrapped, refused: true},
	}

	for _, test := range testCases {
		t.Run(test.desc, func(t *testing.T) {
			err := RefuseUnsupportedListener("epoll", test.ln)

			if !test.refused {
				if err != nil {
					t.Fatalf("RefuseUnsupportedListener() = %v, want nil", err)
				}
				return
			}

			var unsupported *UnsupportedListener
			if !errors.As(err, &unsupported) {
				t.Fatalf("RefuseUnsupportedListener() = %v, want *UnsupportedListener", err)
			}
			if unsupported.Engine != "epoll" {
				t.Errorf("Engine = %q, want epoll", unsupported.Engine)
			}
			if !strings.Contains(unsupported.Type, "tls") {
				t.Errorf("Type = %q, want the TLS listener type", unsupported.Type)
			}
			for _, want := range []string{"epoll", unsupported.Type, "std engine", "TLS"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Error() = %q, want it to name %q", err.Error(), want)
				}
			}
		})
	}
}
