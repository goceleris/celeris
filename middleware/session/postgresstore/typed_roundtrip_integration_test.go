//go:build integration

package postgresstore

import (
	"testing"

	"github.com/goceleris/celeris/middleware/session/internal/storetest"
)

func TestTypedGettersRoundTrip_Integration(t *testing.T) {
	_, s := runWithPG(t)
	storetest.RoundTrip(t, s)
}
