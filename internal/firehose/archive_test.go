package firehose

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func likeEvent(actorDID, targetDID string) JetstreamEvent {
	return JetstreamEvent{
		DID:  actorDID,
		Kind: "commit",
		Commit: &JetstreamCommit{
			Operation:  "create",
			Collection: "social.arabica.alpha.like",
			RKey:       "like1",
			Record:     json.RawMessage(`{"subject":{"uri":"at://` + targetDID + `/social.arabica.alpha.brew/brew1"}}`),
		},
	}
}

func TestReplaySuppressesNotifications(t *testing.T) {
	live := newTestIndex(t)
	liveConsumer, err := NewConsumer(&Config{WantedCollections: []string{"social.arabica.alpha.like"}}, live)
	require.NoError(t, err)
	defer liveConsumer.Stop()

	require.NoError(t, liveConsumer.ProcessEvent(likeEvent("did:plc:actor", "did:plc:target")))
	notes, _, err := live.GetNotifications("did:plc:target", 10, "")
	require.NoError(t, err)
	assert.Len(t, notes, 1, "live events create notifications")

	replay := newTestIndex(t)
	replayConsumer, err := NewConsumer(&Config{WantedCollections: []string{"social.arabica.alpha.like"}}, replay)
	require.NoError(t, err)
	defer replayConsumer.Stop()

	replayConsumer.replaying.Store(true)
	require.NoError(t, replayConsumer.ProcessEvent(likeEvent("did:plc:actor", "did:plc:target")))
	notes, _, err = replay.GetNotifications("did:plc:target", 10, "")
	require.NoError(t, err)
	assert.Empty(t, notes, "replayed history never notifies")
}

func TestSeqCursorRoundTrip(t *testing.T) {
	idx := newTestIndex(t)
	ctx := context.Background()

	seq, err := idx.GetSeqCursor(ctx)
	require.NoError(t, err)
	assert.Zero(t, seq)

	require.NoError(t, idx.SetSeqCursor(ctx, 27015443918))

	c, err := NewConsumer(&Config{WantedCollections: []string{"social.arabica.alpha.brew"}}, idx)
	require.NoError(t, err)
	defer c.Stop()
	assert.Equal(t, int64(27015443918), c.seqCursor.Load())
}

func TestReplayArchiveDegradesOnAuthFailure(t *testing.T) {
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	idx := newTestIndex(t)
	c, err := NewConsumer(&Config{
		Endpoints:         []string{srv.URL},
		WantedCollections: []string{"social.arabica.alpha.brew"},
		APIKey:            "bogus",
	}, idx)
	require.NoError(t, err)
	defer c.Stop()

	done := make(chan struct{})
	go func() { defer close(done); c.replayArchive(context.Background()) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("replayArchive did not return on auth failure")
	}

	assert.NotZero(t, attempts, "the archive endpoint was contacted")
	assert.Zero(t, c.seqCursor.Load(), "no archive position is recorded on failure")
	assert.False(t, c.replaying.Load(), "replay flag cleared after failure")
}
