package redisstore

import (
	"testing"

	"github.com/goceleris/celeris/middleware/session/internal/storetest"
)

// A session stored in Redis comes back from a later request with every number
// as float64; the typed getters return the stored number all the same.
func TestTypedGettersRoundTrip(t *testing.T) {
	client, _ := newTestClient(t)
	storetest.RoundTrip(t, New(client))
}
