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
//	go test -tags=livejetstream -run TestLiveConsumerSmoke ./internal/firehose/ -v -timeout 120s
//
// Set ARABICA_LIVE_SMOKE=1 to run at all. Set ARABICA_JETSTREAM_API_KEY to a
// real archive key to also sweep the sealed archive at startup, and
// ARABICA_JETSTREAM_ARCHIVE_EXPECT=1 to require that the sweep recorded an
// archive position; a bogus key instead proves the archive failure falls back
// to a working live tail.
func TestLiveConsumerSmoke(t *testing.T) {
	if os.Getenv("ARABICA_LIVE_SMOKE") == "" {
		t.Skip("set ARABICA_LIVE_SMOKE=1 to dial production Jetstream")
	}

	idx, err := NewFeedIndex(t.TempDir()+"/smoke.db", time.Hour)
	require.NoError(t, err)
	defer idx.Close()

	cfg := &Config{WantedCollections: []string{"social.arabica.alpha.brew"}}
	cfg.APIKey = os.Getenv("ARABICA_JETSTREAM_API_KEY")
	expectArchive := os.Getenv("ARABICA_JETSTREAM_ARCHIVE_EXPECT") == "1"

	c, err := NewConsumer(cfg, idx)
	require.NoError(t, err)

	started := time.Now()
	c.Start(context.Background())

	require.Eventually(t, func() bool { return c.IsConnected() }, 60*time.Second, 500*time.Millisecond,
		"consumer never reported connected (archive replay plus live tail)")

	stored, err := idx.GetCursor(context.Background())
	require.NoError(t, err)
	require.Greater(t, stored, int64(0), "time cursor was never persisted")

	seq, err := idx.GetSeqCursor(context.Background())
	require.NoError(t, err)
	if expectArchive {
		require.Greater(t, seq, int64(0), "valid archive key but no archive position was recorded")
	}
	if seq > 0 {
		t.Logf("archive position recorded: seq %d", seq)
	} else {
		t.Log("no archive position recorded (expected for a rejected key)")
	}

	c.Stop()
	require.False(t, c.IsConnected())
	t.Logf("connected after %s; persisted cursor %d (archive key: %v)",
		time.Since(started).Round(time.Millisecond), stored, cfg.APIKey != "")
}
