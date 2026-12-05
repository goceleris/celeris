package resource

import (
	"math"
	"strings"
	"testing"
	"time"
)

// A timeout or size below -1 is refused by Validate after WithDefaults, which is
// the order Server.Start and every engine constructor use. WithDefaults used to
// turn every negative value into 0 ("no timeout"), so Validate never saw it.
// -1 keeps meaning "none" and resolves to 0, as before.

type sentinelField struct {
	name string // as the validation message names it
	set  func(c *Config, d time.Duration)
	get  func(c Config) time.Duration
}

var timeoutFields = []sentinelField{
	{"readTimeout", func(c *Config, d time.Duration) { c.ReadTimeout = d }, func(c Config) time.Duration { return c.ReadTimeout }},
	{"readHeaderTimeout", func(c *Config, d time.Duration) { c.ReadHeaderTimeout = d }, func(c Config) time.Duration { return c.ReadHeaderTimeout }},
	{"writeTimeout", func(c *Config, d time.Duration) { c.WriteTimeout = d }, func(c Config) time.Duration { return c.WriteTimeout }},
	{"idleTimeout", func(c *Config, d time.Duration) { c.IdleTimeout = d }, func(c Config) time.Duration { return c.IdleTimeout }},
}

func TestTimeoutBelowMinusOneIsRefused(t *testing.T) {
	for _, f := range timeoutFields {
		for _, d := range []time.Duration{-2, -time.Second, -5 * time.Second, -24 * time.Hour, math.MinInt64} {
			t.Run(f.name+"/"+d.String(), func(t *testing.T) {
				var c Config
				f.set(&c, d)
				// Every pass keeps the value, so the refusal does not depend on
				// how many times a constructor normalised the Config.
				for pass := 1; pass <= 3; pass++ {
					c = c.WithDefaults()
					if got := f.get(c); got != d {
						t.Fatalf("pass %d: WithDefaults changed %v to %v", pass, d, got)
					}
					want := f.name + " must be >= -1, got " + d.String()
					var found bool
					for _, err := range c.Validate() {
						if err.Error() == want {
							found = true
						}
					}
					if !found {
						t.Fatalf("pass %d: Validate() = %v, want an error %q", pass, c.Validate(), want)
					}
				}
			})
		}
	}
}

func TestTimeoutMinusOneIsStillNoTimeout(t *testing.T) {
	for _, f := range timeoutFields {
		t.Run(f.name, func(t *testing.T) {
			var c Config
			f.set(&c, -1)
			for pass := 1; pass <= 3; pass++ {
				c = c.WithDefaults()
				if got := f.get(c); got != 0 {
					t.Fatalf("pass %d: -1 resolves to %v, want 0 (no timeout)", pass, got)
				}
				for _, err := range c.Validate() {
					if strings.Contains(err.Error(), f.name) {
						t.Fatalf("pass %d: -1 refused: %v", pass, err)
					}
				}
			}
		})
	}
}

func TestTimeoutZeroAndPositiveAreUnchanged(t *testing.T) {
	for _, f := range timeoutFields {
		var c Config
		c = c.WithDefaults()
		if f.get(c) <= 0 {
			t.Errorf("%s: 0 no longer resolves to a default", f.name)
		}
		var e Config
		f.set(&e, 3*time.Second)
		e = e.WithDefaults()
		if f.get(e) != 3*time.Second {
			t.Errorf("%s: 3s resolves to %v", f.name, f.get(e))
		}
		for _, err := range e.Validate() {
			if strings.Contains(err.Error(), f.name) {
				t.Errorf("%s: 3s refused: %v", f.name, err)
			}
		}
	}
}

// Only the field set is refused: the others, left at zero, are not.
func TestOneNegativeTimeoutNamesOnlyItself(t *testing.T) {
	c := Config{WriteTimeout: -3 * time.Second}.WithDefaults()
	errs := c.Validate()
	if len(errs) != 1 || errs[0].Error() != "writeTimeout must be >= -1, got -3s" {
		t.Errorf("Validate() = %v, want only the writeTimeout error", errs)
	}
}

func TestMaxRequestBodySizeBelowMinusOneIsRefused(t *testing.T) {
	for _, n := range []int64{-2, -1024, math.MinInt64} {
		c := Config{MaxRequestBodySize: n}
		for pass := 1; pass <= 3; pass++ {
			c = c.WithDefaults()
			if c.MaxRequestBodySize != n {
				t.Fatalf("pass %d: WithDefaults changed %d to %d", pass, n, c.MaxRequestBodySize)
			}
		}
		var found bool
		for _, err := range c.Validate() {
			if strings.HasPrefix(err.Error(), "maxRequestBodySize must be >= -1, got ") {
				found = true
			}
		}
		if !found {
			t.Errorf("MaxRequestBodySize %d: Validate() = %v, want a maxRequestBodySize error", n, c.Validate())
		}
	}
}

func TestMaxRequestBodySizeMinusOneZeroAndPositive(t *testing.T) {
	for _, tc := range []struct{ in, want int64 }{
		{-1, 0},
		{0, DefaultMaxRequestBodySize},
		{1, 1},
		{1 << 20, 1 << 20},
	} {
		c := Config{MaxRequestBodySize: tc.in}
		for pass := 1; pass <= 3; pass++ {
			c = c.WithDefaults()
			if c.MaxRequestBodySize != tc.want {
				t.Fatalf("MaxRequestBodySize %d, pass %d: %d, want %d", tc.in, pass, c.MaxRequestBodySize, tc.want)
			}
		}
		for _, err := range c.Validate() {
			if strings.Contains(err.Error(), "maxRequestBodySize") {
				t.Errorf("MaxRequestBodySize %d refused: %v", tc.in, err)
			}
		}
	}
}
