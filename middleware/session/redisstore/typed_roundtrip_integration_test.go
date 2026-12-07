//go:build integration

package redisstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris/middleware/session/internal/storetest"
)

func TestSessionRedisLive_TypedGettersRoundTrip(t *testing.T) {
	client := newLiveClient(t)
	prefix := fmt.Sprintf("sess-live-typed-%d:", time.Now().UnixNano())
	s := New(client, Options{KeyPrefix: prefix})
	t.Cleanup(func() { _ = s.DeletePrefix(context.Background(), "") })
	storetest.RoundTrip(t, s)
}
