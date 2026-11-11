package firehose

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/stretchr/testify/require"
	"tangled.org/arabica.social/arabica/internal/recordindex"
)

const quarantineDID = "did:plc:abcdefghijklmnopqrstuvwx"
const quarantineLike = "social.arabica.alpha.like"
const quarantineComment = "social.arabica.alpha.comment"
const quarantineBean = "social.arabica.alpha.bean"

func quarantineRecord(collection, key string, rev uint64, fields string) recordindex.Record {
	return recordindex.Record{DID: quarantineDID, Collection: collection, RKey: key, Rev: syntax.NewTIDFromInteger(rev).String(), CID: "bafyreiaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Action: "create", Live: true, Value: json.RawMessage(fmt.Sprintf(`{"$type":%q,%s}`, collection, fields))}
}

func quarantineFixture(t *testing.T) (*recordindex.Store, *FeedIndex, *remoteImporter, func() *remoteImporter) {
	t.Helper()
	collections := []string{quarantineLike, quarantineComment, quarantineBean}
	store, err := recordindex.Open(filepath.Join(t.TempDir(), "upstream.db"), collections, 1000)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	server := httptest.NewServer(store.Handler("test-password"))
	t.Cleanup(server.Close)
	client, err := recordindex.NewClient(server.URL, "test-password")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "projection.db")
	idx, err := NewFeedIndex(path, time.Hour)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, idx.Close()) })
	construct := func() *remoteImporter {
		consumer, err := newRemoteConsumer(&Config{WantedCollections: collections}, idx, client, "test-source")
		require.NoError(t, err)
		return consumer.remote
	}
	restart := func() *remoteImporter {
		require.NoError(t, idx.Close())
		idx, err = NewFeedIndex(path, time.Hour)
		require.NoError(t, err)
		return construct()
	}
	return store, idx, construct(), restart
}

func quarantineCount(t *testing.T, r *remoteImporter, table string) int {
	t.Helper()
	var n int
	require.NoError(t, r.index.db.QueryRow(`SELECT count(*) FROM `+table).Scan(&n))
	return n
}

func quarantineStep(t *testing.T, r *remoteImporter) {
	t.Helper()
	_, err := r.step(context.Background())
	require.NoError(t, err)
}

func TestRemoteQuarantineSnapshotAndRecovery(t *testing.T) {
	ctx := context.Background()
	store, _, r, restart := quarantineFixture(t)
	good := quarantineRecord(quarantineBean, "good", 1, `"createdAt":123,"subject":false,"text":{},"name":"coffee"`)
	poison := quarantineRecord(quarantineLike, "poison", 1, `"subject":123`)
	missing := quarantineRecord(quarantineComment, "missing", 1, `"text":"hello"`)
	for _, rec := range []recordindex.Record{good, poison, missing} {
		require.NoError(t, store.Apply(ctx, rec))
	}
	quarantineStep(t, r)
	require.Equal(t, 1, quarantineCount(t, r, "records"))
	require.Equal(t, 2, quarantineCount(t, r, "remote_quarantine"))
	quarantineStep(t, r)
	r = restart()
	for range 2 {
		quarantineStep(t, r)
	}
	require.Equal(t, 2, quarantineCount(t, r, "remote_quarantine"))
	poison.Rev = syntax.NewTIDFromInteger(2).String()
	poison.Value = json.RawMessage(`{"$type":"social.arabica.alpha.like","subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"}}`)
	require.NoError(t, store.Apply(ctx, poison))
	missing.Rev = syntax.NewTIDFromInteger(2).String()
	missing.Action = "delete"
	missing.Value = nil
	require.NoError(t, store.Apply(ctx, missing))
	quarantineStep(t, r)
	require.Equal(t, 0, quarantineCount(t, r, "remote_quarantine"))
	require.Equal(t, 2, quarantineCount(t, r, "records"))
	require.Equal(t, 1, quarantineCount(t, r, "likes"))
}

func TestRemoteQuarantineChangesRemoveStaleSocialState(t *testing.T) {
	ctx := context.Background()
	store, _, r, restart := quarantineFixture(t)
	quarantineStep(t, r)
	quarantineStep(t, r)
	valid := quarantineRecord(quarantineComment, "comment", 1, `"subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"},"text":"hello"`)
	require.NoError(t, store.Apply(ctx, valid))
	quarantineStep(t, r)
	require.Equal(t, 1, quarantineCount(t, r, "notifications"))
	invalid := valid
	invalid.Rev = syntax.NewTIDFromInteger(2).String()
	invalid.Value = json.RawMessage(`{"$type":"social.arabica.alpha.comment","subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"},"text":123}`)
	good := quarantineRecord(quarantineBean, "good", 1, `"name":"coffee"`)
	require.NoError(t, store.Apply(ctx, invalid))
	require.NoError(t, store.Apply(ctx, good))
	quarantineStep(t, r)
	require.Equal(t, 1, quarantineCount(t, r, "records"))
	require.Equal(t, 0, quarantineCount(t, r, "comments"))
	require.Equal(t, 0, quarantineCount(t, r, "notifications"))
	require.Equal(t, 1, quarantineCount(t, r, "remote_quarantine"))
	r = restart()
	quarantineStep(t, r)
	p, err := r.progress(ctx)
	require.NoError(t, err)
	require.NoError(t, r.applyPage(ctx, []recordindex.Record{valid, invalid}, p))
	require.Equal(t, 1, quarantineCount(t, r, "remote_quarantine"))
	valid.Rev = syntax.NewTIDFromInteger(3).String()
	require.NoError(t, store.Apply(ctx, valid))
	quarantineStep(t, r)
	require.Equal(t, 0, quarantineCount(t, r, "remote_quarantine"))
	require.Equal(t, 1, quarantineCount(t, r, "comments"))
}

func TestRemoteQuarantineStorageFailureRollsBackPage(t *testing.T) {
	ctx := context.Background()
	store, _, r, _ := quarantineFixture(t)
	quarantineStep(t, r)
	quarantineStep(t, r)
	before, err := r.progress(ctx)
	require.NoError(t, err)
	poison := quarantineRecord(quarantineLike, "bad", 1, `"subject":false`)
	good := quarantineRecord(quarantineBean, "good", 1, `"name":"coffee"`)
	require.NoError(t, store.Apply(ctx, poison))
	require.NoError(t, store.Apply(ctx, good))
	_, err = r.index.db.Exec(`CREATE TRIGGER fail_projection BEFORE INSERT ON records BEGIN SELECT RAISE(ABORT,'disk failure test'); END`)
	require.NoError(t, err)
	_, err = r.step(ctx)
	require.ErrorContains(t, err, "disk failure test")
	after, err := r.progress(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, 0, quarantineCount(t, r, "remote_quarantine"))
	require.Equal(t, 0, quarantineCount(t, r, "remote_records"))
	require.Equal(t, 0, quarantineCount(t, r, "records"))
	_, err = r.index.db.Exec(`DROP TRIGGER fail_projection`)
	require.NoError(t, err)
	quarantineStep(t, r)
	require.Equal(t, 1, quarantineCount(t, r, "records"))
	require.Equal(t, 1, quarantineCount(t, r, "remote_quarantine"))
}

func TestRemoteQuarantinePreservesLocalFence(t *testing.T) {
	ctx := context.Background()
	store, idx, r, _ := quarantineFixture(t)
	initial := quarantineRecord(quarantineLike, "like", 1, `"subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"}`)
	require.NoError(t, store.Apply(ctx, initial))
	quarantineStep(t, r)
	quarantineStep(t, r)
	local := json.RawMessage(`{"$type":"social.arabica.alpha.like","subject":{"uri":"at://did:plc:local/social.arabica.alpha.brew/key"}}`)
	require.NoError(t, idx.witness.remoteWitnessMutation(ctx, initial.DID, initial.Collection, initial.RKey, local, false))
	initial.Rev = syntax.NewTIDFromInteger(2).String()
	initial.Value = json.RawMessage(`{"$type":"social.arabica.alpha.like"}`)
	require.NoError(t, store.Apply(ctx, initial))
	quarantineStep(t, r)
	rec, err := idx.GetRecord(ctx, initial.URI())
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.JSONEq(t, string(local), string(rec.Record))
	require.Equal(t, 0, quarantineCount(t, r, "remote_quarantine"))
}

func TestRemoteQuarantineMultipageSnapshotRestart(t *testing.T) {
	ctx := context.Background()
	store, _, r, restart := quarantineFixture(t)
	for i := 0; i < recordindex.MaxPageSize+2; i++ {
		rec := quarantineRecord(quarantineLike, fmt.Sprintf("key%03d", i), 1, `"subject":{}`)
		require.NoError(t, store.Apply(ctx, rec))
	}
	quarantineStep(t, r)
	p, err := r.progress(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, p.next)
	require.Equal(t, recordindex.MaxPageSize, quarantineCount(t, r, "remote_quarantine"))
	r = restart()
	quarantineStep(t, r)
	quarantineStep(t, r)
	quarantineStep(t, r)
	require.Equal(t, recordindex.MaxPageSize+2, quarantineCount(t, r, "remote_quarantine"))
	p, err = r.progress(ctx)
	require.NoError(t, err)
	require.Equal(t, "changes", p.phase)
}

func TestRemoteQuarantineHistoricalPoisonFollowedByCorrection(t *testing.T) {
	ctx := context.Background()
	store, _, r, _ := quarantineFixture(t)
	quarantineStep(t, r)
	quarantineStep(t, r)
	poison := quarantineRecord(quarantineComment, "comment", 1, `"subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"},"parent":123`)
	require.NoError(t, store.Apply(ctx, poison))
	valid := quarantineRecord(quarantineComment, "comment", 2, `"subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"},"text":"corrected"`)
	require.NoError(t, store.Apply(ctx, valid))
	good := quarantineRecord(quarantineLike, "like", 1, `"subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"},"text":{},"parent":123`)
	require.NoError(t, store.Apply(ctx, good))
	quarantineStep(t, r)
	require.Equal(t, 0, quarantineCount(t, r, "remote_quarantine"))
	require.Equal(t, 1, quarantineCount(t, r, "comments"))
	require.Equal(t, 1, quarantineCount(t, r, "likes"))
	require.Equal(t, 2, quarantineCount(t, r, "records"))
}

func TestRemoteQuarantineCleanupFailureRollsBackPage(t *testing.T) {
	for _, failure := range []struct{ name, trigger string }{
		{"delete", `CREATE TRIGGER fail_cleanup BEFORE DELETE ON records BEGIN SELECT RAISE(ABORT,'cleanup failure test'); END`},
		{"quarantine", `CREATE TRIGGER fail_cleanup BEFORE INSERT ON remote_quarantine BEGIN SELECT RAISE(ABORT,'cleanup failure test'); END`},
	} {
		t.Run(failure.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, r, _ := quarantineFixture(t)
			quarantineStep(t, r)
			quarantineStep(t, r)
			rec := quarantineRecord(quarantineComment, "comment", 1, `"subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/key"},"text":"hello"`)
			require.NoError(t, store.Apply(ctx, rec))
			quarantineStep(t, r)
			before, err := r.progress(ctx)
			require.NoError(t, err)
			rec.Rev = syntax.NewTIDFromInteger(2).String()
			rec.Value = json.RawMessage(`{"$type":"social.arabica.alpha.comment"}`)
			require.NoError(t, store.Apply(ctx, rec))
			_, err = r.index.db.Exec(failure.trigger)
			require.NoError(t, err)
			_, err = r.step(ctx)
			require.ErrorContains(t, err, "cleanup failure test")
			after, err := r.progress(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Equal(t, 1, quarantineCount(t, r, "comments"))
			require.Equal(t, 1, quarantineCount(t, r, "records"))
			require.Equal(t, 1, quarantineCount(t, r, "notifications"))
			require.Equal(t, 0, quarantineCount(t, r, "remote_quarantine"))
			_, err = r.index.db.Exec(`DROP TRIGGER fail_cleanup`)
			require.NoError(t, err)
			quarantineStep(t, r)
			require.Equal(t, 0, quarantineCount(t, r, "records"))
			require.Equal(t, 0, quarantineCount(t, r, "comments"))
			require.Equal(t, 0, quarantineCount(t, r, "notifications"))
			require.Equal(t, 1, quarantineCount(t, r, "remote_quarantine"))
		})
	}
}
