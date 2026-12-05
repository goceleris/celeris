package resource

import (
	"math"
	"testing"
)

// ConnLimit builds a limiter only from a positive Resources.MaxConns. A value
// that is not positive, whatever way it got here, is no limit (nil), never a
// limit that would refuse every connection or wrap around.
func TestConnLimitOnlyFromAPositiveMaxConns(t *testing.T) {
	for _, n := range []int{0, -1, math.MinInt} {
		c := Config{Resources: Resources{MaxConns: n}}.WithDefaults()
		if l := c.ConnLimit(); l != nil {
			t.Errorf("MaxConns %d built a limiter of %d", n, l.Max())
		}
	}
	if l := (Config{Resources: Resources{MaxConns: 5}}).ConnLimit(); l == nil || l.Max() != 5 {
		t.Errorf("MaxConns 5 built %v", l)
	}
}
