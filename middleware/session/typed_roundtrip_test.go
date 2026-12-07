package session_test

import (
	"testing"

	"github.com/goceleris/celeris/middleware/session"
	"github.com/goceleris/celeris/middleware/session/internal/storetest"
)

// The memory store keeps the JSON bytes the session middleware hands it, so
// this is the same round trip a Redis, PostgreSQL or memcached store gives.
func TestTypedGettersRoundTripMemoryStore(t *testing.T) {
	storetest.RoundTrip(t, session.NewMemoryStore())
}
