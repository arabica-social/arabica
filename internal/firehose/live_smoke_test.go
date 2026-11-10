//go:build livejetstream

package firehose

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestLiveConsumerSmoke dials the real public Jetstream v2 hosts. Run with:
//
//	go test -tags=livejetstream -run TestLiveConsumerSmoke ./internal/firehose/ -v -timeout 90s
func TestLiveConsumerSmoke(t *testing.T) {
	if os.Getenv("ARABICA_LIVE_SMOKE") == "" {
		t.Skip("set ARABICA_LIVE_SMOKE=1 to dial production Jetstream")
	}

	idx, err := NewFeedIndex(t.TempDir()+"/smoke.db", time.Hour)
	require.NoError(t, err)
	defer idx.Close()

	c, err := NewConsumer(&Config{WantedCollections: []string{"social.arabica.alpha.brew"}}, idx)
	require.NoError(t, err)

	started := time.Now()
	c.Start(context.Background())

	require.Eventually(t, func() bool { return c.IsConnected() }, 30*time.Second, 500*time.Millisecond,
		"consumer never reported connected")

	stored, err := idx.GetCursor(context.Background())
	require.NoError(t, err)
	require.Greater(t, stored, int64(0), "cursor was never persisted")

	c.Stop()
	require.False(t, c.IsConnected())
	t.Logf("connected after %s; persisted cursor %d", time.Since(started).Round(time.Millisecond), stored)
}
