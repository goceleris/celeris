package postgres

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/internal/eventloop"
	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// The ParameterStatus messages of the startup are in ServerParam after the
// connect (v1.5.11 dropped them: the startup replaced the map the messages had
// been stored in), the interval pin follows the same value, and a later
// ParameterStatus (the server reports a changed SET) replaces it.
func TestServerParamKeepsTheStartupValues(t *testing.T) {
	addr := startFakePG(t, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		readStartup(t, c)
		_ = writeAuthOK(c)
		for _, kv := range []string{"server_version\x0016.13 (Debian)", "client_encoding\x00UTF8", "DateStyle\x00ISO, MDY"} {
			_ = writeMsg(c, protocol.BackendParameterStatus, []byte(kv+"\x00"))
		}
		_ = writeBackendKeyData(c, 1, 2)
		_ = writeReadyForQuery(c, 'I')
		time.Sleep(50 * time.Millisecond)
		_ = writeMsg(c, protocol.BackendParameterStatus, []byte("DateStyle\x00SQL, DMY\x00"))
		_ = writeMsg(c, protocol.BackendParameterStatus, []byte("application_name\x00svc\x00"))
		_, _ = io.Copy(io.Discard, c)
	})
	prov, err := eventloop.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eventloop.Release(prov)
	host, port, _ := net.SplitHostPort(addr)
	dsn := DSN{Host: host, Port: port, User: "u", Options: Options{SSLMode: "disable"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := dialConn(ctx, prov, nil, dsn, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if v := c.ServerParam("server_version"); v != "16.13 (Debian)" {
		t.Errorf("server_version after connect = %q", v)
	}
	if v := c.ServerParam("client_encoding"); v != "UTF8" {
		t.Errorf("client_encoding after connect = %q", v)
	}
	if !c.pre17.Load() {
		t.Error("the interval pin did not read the connection's server_version")
	}
	deadline := time.Now().Add(2 * time.Second)
	for c.ServerParam("application_name") != "svc" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if v := c.ServerParam("DateStyle"); v != "SQL, DMY" {
		t.Errorf("DateStyle after a reported change = %q, want the new value", v)
	}
	if v := c.ServerParam("application_name"); v != "svc" {
		t.Errorf("application_name = %q", v)
	}
	if v := c.ServerParam("server_version"); v != "16.13 (Debian)" {
		t.Errorf("server_version after a later ParameterStatus = %q", v)
	}
}
