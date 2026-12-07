//go:build integration

package memcachedstore

import (
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris/middleware/session/internal/storetest"
)

func TestSessionMemcachedLive_TypedGettersRoundTrip(t *testing.T) {
	c := newLiveClient(t)
	prefix := fmt.Sprintf("sess-live-typed-%d:", time.Now().UnixNano())
	storetest.RoundTrip(t, New(c, Options{KeyPrefix: prefix}))
}
