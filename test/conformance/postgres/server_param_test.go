//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/postgres"
)

// serverParam reads ServerParam of the connection under c.
func serverParam(t *testing.T, c *sql.Conn, name string) string {
	t.Helper()
	var v string
	if err := c.Raw(func(dc any) error {
		v = dc.(*postgres.Conn).ServerParam(name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

// ServerParam holds what the server reported at startup (server_version,
// client_encoding, ...), which v1.5.11 lost (the startup replaced the map the
// ParameterStatus messages had been stored in), and follows a later change the
// server reports (SET application_name, DateStyle, client_encoding).
func TestServerParamAgainstServer(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	var show string
	if err := c.QueryRowContext(ctx, "SHOW server_version").Scan(&show); err != nil {
		t.Fatal(err)
	}
	if v := serverParam(t, c, "server_version"); v == "" || v != show {
		t.Errorf("ServerParam(server_version) = %q after connect, SHOW server_version = %q", v, show)
	}
	if v := serverParam(t, c, "client_encoding"); v != "UTF8" {
		t.Errorf("ServerParam(client_encoding) = %q after connect, want UTF8", v)
	}
	if v := serverParam(t, c, "standard_conforming_strings"); v != "on" {
		t.Errorf("ServerParam(standard_conforming_strings) = %q after connect, want on", v)
	}
	for _, s := range []struct{ set, reset, name, want, initial string }{
		{"SET application_name = 'celeris_sp'", "RESET application_name", "application_name", "celeris_sp", ""},
		{"SET DateStyle = 'SQL, DMY'", "RESET DateStyle", "DateStyle", "SQL, DMY", ""},
		{"SET client_encoding = 'SQL_ASCII'", "RESET client_encoding", "client_encoding", "SQL_ASCII", "UTF8"},
	} {
		before := serverParam(t, c, s.name)
		if _, err := c.ExecContext(ctx, s.set); err != nil {
			t.Fatalf("%s: %v", s.set, err)
		}
		if v := serverParam(t, c, s.name); v != s.want {
			t.Errorf("after %s: ServerParam(%s) = %q, want %q", s.set, s.name, v, s.want)
		}
		if _, err := c.ExecContext(ctx, s.reset); err != nil {
			t.Fatalf("%s: %v", s.reset, err)
		}
		if v := serverParam(t, c, s.name); v != before {
			t.Errorf("after %s: ServerParam(%s) = %q, want %q again", s.reset, s.name, v, before)
		}
	}
}
