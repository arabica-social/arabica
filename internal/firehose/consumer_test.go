package firehose

import (
	"context"
	"testing"

	js "github.com/bluesky-social/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetricOperation(t *testing.T) {
	assert.Equal(t, "create", metricOperation("create"))
	assert.Equal(t, "update", metricOperation("update"))
	assert.Equal(t, "delete", metricOperation("delete"))
	assert.Equal(t, "unknown", metricOperation("surprise"))
}

func TestToPipelineEvent(t *testing.T) {
	evt := &js.Event{
		DID:    "did:plc:abc",
		TimeUS: 1234567890123456,
		Kind:   js.KindCommit,
		Commit: &js.Commit{
			Operation:  js.OpCreate,
			Collection: "social.arabica.alpha.brew",
			Rkey:       "3kg7abcd",
			Rev:        "3kg7rev",
			CID:        "bafyreicid",
			Record:     map[string]any{"$type": "social.arabica.alpha.brew", "bean": "ethiopia"},
		},
	}

	got, err := toPipelineEvent(evt)
	require.NoError(t, err)
	assert.Equal(t, "commit", got.Kind)
	assert.Equal(t, "did:plc:abc", got.DID)
	assert.Equal(t, int64(1234567890123456), got.TimeUS)
	require.NotNil(t, got.Commit)
	assert.Equal(t, "create", got.Commit.Operation)
	assert.Equal(t, "social.arabica.alpha.brew", got.Commit.Collection)
	assert.Equal(t, "3kg7abcd", got.Commit.RKey)
	assert.Equal(t, "3kg7rev", got.Commit.Rev)
	assert.Equal(t, "bafyreicid", got.Commit.CID)
	assert.JSONEq(t, `{"$type":"social.arabica.alpha.brew","bean":"ethiopia"}`, string(got.Commit.Record))

	evt.Commit.Operation = js.OpDelete
	evt.Commit.Record = nil
	del, err := toPipelineEvent(evt)
	require.NoError(t, err)
	assert.Nil(t, del.Commit.Record)
	assert.Equal(t, "delete", del.Commit.Operation)

	nonCommit := &js.Event{DID: "did:plc:abc", Kind: js.KindIdentity, Identity: &js.Identity{Handle: "a.example"}}
	bare, err := toPipelineEvent(nonCommit)
	require.NoError(t, err)
	assert.Nil(t, bare.Commit)
}

func TestNewConsumerValidatesCollections(t *testing.T) {
	idx := newTestIndex(t)
	_, err := NewConsumer(&Config{WantedCollections: []string{"not a nsid"}}, idx)
	assert.Error(t, err)
}

func TestNewConsumerSeedsCursorAndHosts(t *testing.T) {
	idx := newTestIndex(t)
	require.NoError(t, idx.SetCursor(context.Background(), 1794280005764529))

	c, err := NewConsumer(&Config{WantedCollections: []string{"social.arabica.alpha.brew"}}, idx)
	require.NoError(t, err)
	defer c.Stop()

	assert.Equal(t, int64(1794280005764529), c.cursor.Load())
	assert.Equal(t, DefaultJetstreamEndpoints, c.hosts)
}
