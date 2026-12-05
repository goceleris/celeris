package celeris

import (
	"math"
	"strings"
	"testing"
	"time"
)

// Start refuses a timeout or size below -1 with a config validation error that
// names the field, and still takes -1 (no timeout, unlimited). The check is made
// before an engine is chosen, so the std engine refuses too.

func TestStartRefusesValuesBelowMinusOne(t *testing.T) {
	for _, tc := range []struct {
		field string
		cfg   Config
		want  string
	}{
		{"ReadTimeout -2ns", Config{ReadTimeout: -2}, "readTimeout must be >= -1, got -2ns"},
		{"ReadTimeout -5s", Config{ReadTimeout: -5 * time.Second}, "readTimeout must be >= -1, got -5s"},
		{"ReadHeaderTimeout -2ns", Config{ReadHeaderTimeout: -2}, "readHeaderTimeout must be >= -1, got -2ns"},
		{"ReadHeaderTimeout -5s", Config{ReadHeaderTimeout: -5 * time.Second}, "readHeaderTimeout must be >= -1, got -5s"},
		{"WriteTimeout -2ns", Config{WriteTimeout: -2}, "writeTimeout must be >= -1, got -2ns"},
		{"WriteTimeout -5s", Config{WriteTimeout: -5 * time.Second}, "writeTimeout must be >= -1, got -5s"},
		{"IdleTimeout -2ns", Config{IdleTimeout: -2}, "idleTimeout must be >= -1, got -2ns"},
		{"IdleTimeout -5s", Config{IdleTimeout: -5 * time.Second}, "idleTimeout must be >= -1, got -5s"},
		{"MaxRequestBodySize -2", Config{MaxRequestBodySize: -2}, "maxRequestBodySize must be >= -1, got -2"},
		{"MaxRequestBodySize min", Config{MaxRequestBodySize: math.MinInt64}, "maxRequestBodySize must be >= -1, got -9223372036854775808"},
		{"MaxFormSize -2", Config{MaxFormSize: -2}, "maxFormSize must be >= -1, got -2"},
		{"MaxFormSize -1 MiB", Config{MaxFormSize: -1 << 20}, "maxFormSize must be >= -1, got -1048576"},
	} {
		t.Run(tc.field, func(t *testing.T) {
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

// The message of a Config that sets all of them lists each field once.
func TestStartListsEveryRefusedField(t *testing.T) {
	s := New(Config{
		Engine: Std, Addr: "127.0.0.1:0",
		ReadTimeout: -5 * time.Second, ReadHeaderTimeout: -5 * time.Second,
		WriteTimeout: -5 * time.Second, IdleTimeout: -5 * time.Second,
		MaxRequestBodySize: -5, MaxFormSize: -5,
	})
	_, err := s.prepare()
	if err == nil {
		t.Fatal("the server was prepared")
	}
	for _, name := range []string{"readTimeout", "readHeaderTimeout", "writeTimeout", "idleTimeout", "maxRequestBodySize", "maxFormSize"} {
		if n := strings.Count(err.Error(), name+" must be >= -1"); n != 1 {
			t.Errorf("%s appears %d times in %q, want once", name, n, err)
		}
	}
}

// -1 is accepted for each field and resolves as before: no timeout (0 in the
// resolved config), no body limit.
func TestMinusOneIsAcceptedAndMeansNone(t *testing.T) {
	c := Config{
		ReadTimeout: -1, ReadHeaderTimeout: -1, WriteTimeout: -1, IdleTimeout: -1,
		MaxRequestBodySize: -1, MaxFormSize: -1,
	}
	rc := c.toResourceConfig().WithDefaults()
	if errs := append(rc.Validate(), c.validateOwnFields()...); len(errs) != 0 {
		t.Fatalf("-1 refused: %v", errs)
	}
	if rc.ReadTimeout != 0 || rc.ReadHeaderTimeout != 0 || rc.WriteTimeout != 0 || rc.IdleTimeout != 0 {
		t.Errorf("-1 timeouts resolve to %v %v %v %v, want all 0 (none)", rc.ReadTimeout, rc.ReadHeaderTimeout, rc.WriteTimeout, rc.IdleTimeout)
	}
	if rc.MaxRequestBodySize != 0 {
		t.Errorf("MaxRequestBodySize -1 resolves to %d, want 0 (unlimited)", rc.MaxRequestBodySize)
	}
}

// Zero and ordinary values are accepted and keep their meaning.
func TestZeroAndPositiveValuesAreAccepted(t *testing.T) {
	for _, c := range []Config{
		{},
		{ReadTimeout: time.Second, ReadHeaderTimeout: time.Second, WriteTimeout: time.Second, IdleTimeout: time.Second, MaxRequestBodySize: 1 << 20, MaxFormSize: 1 << 20},
	} {
		rc := c.toResourceConfig().WithDefaults()
		if errs := append(rc.Validate(), c.validateOwnFields()...); len(errs) != 0 {
			t.Errorf("%+v refused: %v", c, errs)
		}
	}
}
