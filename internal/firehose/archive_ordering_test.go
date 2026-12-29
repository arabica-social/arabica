package firehose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream/segment"
	"github.com/jcalabro/atmos/cbor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const archiveCollection = "social.arabica.alpha.bean"
const archiveDID = "did:plc:abcdefghijklmnopqrstuvwx"
const archiveTime int64 = 1_730_000_000_000_000

func archiveCommit(rkey, operation string, rev uint64, timestamp int64, name string) JetstreamEvent {
	event := JetstreamEvent{DID: archiveDID, Kind: "commit", TimeUS: timestamp, Commit: &JetstreamCommit{Collection: archiveCollection, RKey: rkey, Operation: operation, Rev: syntax.NewTIDFromInteger(rev).String()}}
	if operation != "delete" {
		event.Commit.Record = json.RawMessage(fmt.Sprintf(`{"$type":%q,"name":%q}`, archiveCollection, name))
	}
	return event
}

func archiveSegment(t *testing.T, firstSeq uint64, events ...JetstreamEvent) []byte {
	t.Helper()
	const filename = "seg_0000000000.jss"
	path := filepath.Join(t.TempDir(), filename)
	writer, err := segment.New(segment.Config{Path: path, MaxEventsPerBlock: len(events)})
	require.NoError(t, err)
	for i, event := range events {
		kind := segment.KindCreate
		if event.Commit.Operation == "update" {
			kind = segment.KindUpdate
		}
		if event.Commit.Operation == "delete" {
			kind = segment.KindDelete
		}
		var payload []byte
		if kind != segment.KindDelete {
			var value map[string]any
			require.NoError(t, json.Unmarshal(event.Commit.Record, &value))
			payload, err = cbor.Marshal(value)
			require.NoError(t, err)
		}
		_, err = writer.Append(segment.Event{Seq: firstSeq + uint64(i), WitnessedAt: event.TimeUS, Kind: kind, DID: event.DID, Collection: event.Commit.Collection, Rkey: event.Commit.RKey, Rev: event.Commit.Rev, Payload: payload})
		require.NoError(t, err)
	}
	_, err = writer.Seal()
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

func archiveFixture(t *testing.T, events ...JetstreamEvent) (string, *atomic.Int64) {
	t.Helper()
	const filename = "seg_0000000000.jss"
	raw := archiveSegment(t, 1, events...)
	downloads := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/xrpc/network.bsky.jetstream.planSnapshot":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"plannedThroughSeq":%d,"sealedTipSeq":%d,"segments":[{"name":%q,"index":0,"checksum":"aaaaaaaaaaaaaaaa","minSeq":1,"maxSeq":%d,"mode":"segment"}],"stats":{"segmentsExamined":1,"segmentsMatched":1,"blocksMatched":%d,"entries":%d}}`, len(events), len(events), filename, len(events), len(events), len(events))
		case "/xrpc/network.bsky.jetstream.getSegment":
			downloads.Add(1)
			http.ServeContent(w, r, filename, time.Unix(1730000000, 0), bytes.NewReader(raw))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, downloads
}

func replayFixture(t *testing.T, idx *FeedIndex, endpoint string) *Consumer {
	t.Helper()
	consumer, err := NewConsumer(&Config{Endpoints: []string{endpoint}, APIKey: "test-key", WantedCollections: []string{archiveCollection}}, idx)
	require.NoError(t, err)
	t.Cleanup(consumer.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, consumer.replayArchive(ctx))
	return consumer
}

func requireArchiveName(t *testing.T, idx *FeedIndex, key, name string) {
	t.Helper()
	got, err := idx.GetRecord(context.Background(), "at://"+archiveDID+"/"+archiveCollection+"/"+key)
	require.NoError(t, err)
	if name == "" {
		require.Nil(t, got)
		return
	}
	require.NotNil(t, got)
	var value map[string]any
	require.NoError(t, json.Unmarshal(got.Record, &value))
	require.Equal(t, name, value["name"])
}

func archiveCount(t *testing.T, idx *FeedIndex, table string) int {
	t.Helper()
	var n int
	require.NoError(t, idx.db.QueryRow(`SELECT count(*) FROM `+table).Scan(&n))
	return n
}

func TestOrderedCommitPoisonRecordDoesNotBlockLiveStream(t *testing.T) {
	const likeCollection = "social.arabica.alpha.like"
	idx := newTestIndex(t)
	consumer, err := NewConsumer(&Config{WantedCollections: []string{archiveCollection, likeCollection}}, idx)
	require.NoError(t, err)
	t.Cleanup(consumer.Stop)

	validLike := JetstreamEvent{DID: archiveDID, Kind: "commit", TimeUS: archiveTime, Commit: &JetstreamCommit{Operation: "create", Collection: likeCollection, RKey: "like1", Rev: syntax.NewTIDFromInteger(1).String(), Record: json.RawMessage(`{"$type":"social.arabica.alpha.like","subject":{"uri":"at://did:plc:target/social.arabica.alpha.brew/brew1"}}`)}}
	require.NoError(t, consumer.ProcessEvent(validLike))
	require.Equal(t, 1, archiveCount(t, idx, "likes"))
	require.Equal(t, 1, archiveCount(t, idx, "notifications"))

	poison := validLike
	poison.TimeUS = archiveTime + 1
	poison.Commit = &JetstreamCommit{Operation: "update", Collection: likeCollection, RKey: "like1", Rev: syntax.NewTIDFromInteger(2).String(), Record: json.RawMessage(`{"$type":"social.arabica.alpha.like","subject":123}`)}
	require.NoError(t, consumer.ProcessEvent(poison))
	got, err := idx.GetRecord(context.Background(), "at://"+archiveDID+"/"+likeCollection+"/like1")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.JSONEq(t, string(poison.Commit.Record), string(got.Record))
	require.Equal(t, 0, archiveCount(t, idx, "likes"))
	require.Equal(t, 0, archiveCount(t, idx, "notifications"))
	var stateRev string
	require.NoError(t, idx.db.QueryRow(`SELECT rev FROM jetstream_record_state WHERE uri=?`, "at://"+archiveDID+"/"+likeCollection+"/like1").Scan(&stateRev))
	require.Equal(t, poison.Commit.Rev, stateRev)

	require.NoError(t, consumer.ProcessEvent(poison))
	badBody := JetstreamEvent{DID: archiveDID, Kind: "commit", TimeUS: archiveTime + 2, Commit: &JetstreamCommit{Operation: "create", Collection: archiveCollection, RKey: "badbody", Rev: syntax.NewTIDFromInteger(3).String(), Record: json.RawMessage(`[1,2,3]`)}}
	require.NoError(t, consumer.ProcessEvent(badBody))
	got, err = idx.GetRecord(context.Background(), "at://"+archiveDID+"/"+archiveCollection+"/badbody")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.JSONEq(t, `[1,2,3]`, string(got.Record))

	next := archiveCommit("after-poison", "create", 4, archiveTime+3, "after")
	require.NoError(t, consumer.ProcessEvent(next))
	requireArchiveName(t, idx, "after-poison", "after")

	consumer.replaying.Store(true)
	staleCreate := validLike
	require.NoError(t, consumer.ProcessEvent(staleCreate))
	consumer.replaying.Store(false)
	require.Equal(t, 0, archiveCount(t, idx, "likes"))
	require.Equal(t, 0, archiveCount(t, idx, "notifications"))
}

func TestOrderedCommitRollsBackProjectionWhenStateWriteFails(t *testing.T) {
	idx := newTestIndex(t)
	consumer, err := NewConsumer(&Config{WantedCollections: []string{archiveCollection}}, idx)
	require.NoError(t, err)
	t.Cleanup(consumer.Stop)
	_, err = idx.db.Exec(`CREATE TRIGGER reject_state BEFORE INSERT ON jetstream_record_state BEGIN SELECT RAISE(ABORT,'test state failure'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, consumer.ProcessEvent(archiveCommit("atomic", "create", 1, archiveTime, "victim")), "test state failure")
	require.Equal(t, 0, archiveCount(t, idx, "records"))
	require.Equal(t, 0, archiveCount(t, idx, "jetstream_record_state"))
	_, err = idx.db.Exec(`DROP TRIGGER reject_state`)
	require.NoError(t, err)
	require.NoError(t, consumer.ProcessEvent(archiveCommit("atomic", "create", 1, archiveTime, "victim")))
	requireArchiveName(t, idx, "atomic", "victim")
}

func TestArchiveWirePoisonRecordDoesNotStopReplay(t *testing.T) {
	const likeCollection = "social.arabica.alpha.like"
	idx := newTestIndex(t)
	poison := JetstreamEvent{DID: archiveDID, Kind: "commit", TimeUS: archiveTime, Commit: &JetstreamCommit{Operation: "create", Collection: likeCollection, RKey: "poison", Rev: syntax.NewTIDFromInteger(1).String(), Record: json.RawMessage(`{"$type":"social.arabica.alpha.like","subject":{"uri":"https://not-an-at-uri.example/x"}}`)}}
	endpoint, downloads := archiveFixture(t, poison, archiveCommit("fresh", "create", 2, archiveTime+1, "fresh"))
	consumer, err := NewConsumer(&Config{Endpoints: []string{endpoint}, APIKey: "test-key", WantedCollections: []string{archiveCollection, likeCollection}}, idx)
	require.NoError(t, err)
	t.Cleanup(consumer.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, consumer.replayArchive(ctx))
	require.Positive(t, downloads.Load())
	require.Equal(t, int64(2), consumer.seqCursor.Load())
	require.Equal(t, 0, archiveCount(t, idx, "likes"))
	got, err := idx.GetRecord(context.Background(), "at://"+archiveDID+"/"+likeCollection+"/poison")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.JSONEq(t, string(poison.Commit.Record), string(got.Record))
	requireArchiveName(t, idx, "fresh", "fresh")
}

func TestArchiveWirePreservesNewerStateAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	idx, err := NewFeedIndex(path, time.Hour)
	require.NoError(t, err)
	consumer, err := NewConsumer(&Config{WantedCollections: []string{archiveCollection}}, idx)
	require.NoError(t, err)
	require.NoError(t, consumer.ProcessEvent(archiveCommit("deleted", "create", 1, archiveTime, "old")))
	require.NoError(t, consumer.ProcessEvent(archiveCommit("deleted", "delete", 3, archiveTime+30, "")))
	require.NoError(t, consumer.ProcessEvent(archiveCommit("updated", "update", 4, archiveTime+40, "new")))
	require.NoError(t, consumer.ProcessEvent(archiveCommit("created", "create", 4, archiveTime+40, "new create")))
	require.NoError(t, idx.SetCursor(ctx, archiveTime+50))
	consumer.Stop()
	require.NoError(t, idx.Close())
	idx, err = NewFeedIndex(path, time.Hour)
	require.NoError(t, err)
	defer idx.Close()
	endpoint, downloads := archiveFixture(t,
		archiveCommit("deleted", "create", 1, archiveTime+60, "old"),
		archiveCommit("updated", "update", 2, archiveTime+61, "old"),
		archiveCommit("created", "delete", 2, archiveTime+62, ""),
		archiveCommit("fresh", "create", 5, archiveTime+63, "fresh"))
	replay := replayFixture(t, idx, endpoint)
	require.Positive(t, downloads.Load())
	require.Equal(t, int64(4), replay.seqCursor.Load())
	requireArchiveName(t, idx, "deleted", "")
	requireArchiveName(t, idx, "updated", "new")
	requireArchiveName(t, idx, "created", "new create")
	requireArchiveName(t, idx, "fresh", "fresh")
	require.NoError(t, replay.ProcessEvent(archiveCommit("deleted", "create", 6, archiveTime+70, "recreated")))
	requireArchiveName(t, idx, "deleted", "recreated")
}

func TestArchiveWireLegacyCursorBarrier(t *testing.T) {
	idx := newTestIndex(t)
	ctx := context.Background()
	require.NoError(t, idx.UpsertRecord(ctx, archiveDID, archiveCollection, "updated", "", json.RawMessage(`{"name":"new"}`), archiveTime+20))
	require.NoError(t, idx.SetCursor(ctx, archiveTime+50))
	endpoint, downloads := archiveFixture(t,
		archiveCommit("deleted", "create", 1, archiveTime, "old"),
		archiveCommit("updated", "update", 2, archiveTime+1, "old"),
		archiveCommit("unseen", "create", 1, archiveTime+2, "unseen"))
	replay := replayFixture(t, idx, endpoint)
	require.Positive(t, downloads.Load())
	require.Equal(t, int64(3), replay.seqCursor.Load())
	require.Equal(t, archiveTime+50, replay.cursor.Load())
	requireArchiveName(t, idx, "deleted", "")
	requireArchiveName(t, idx, "updated", "new")
	requireArchiveName(t, idx, "unseen", "")
}

func TestArchiveWireFreshIndexFullHistory(t *testing.T) {
	idx := newTestIndex(t)
	endpoint, _ := archiveFixture(t,
		archiveCommit("deleted", "create", 1, archiveTime, "old"),
		archiveCommit("deleted", "delete", 2, archiveTime+1, ""),
		archiveCommit("updated", "create", 1, archiveTime+2, "old"),
		archiveCommit("updated", "update", 3, archiveTime+3, "new"))
	replay := replayFixture(t, idx, endpoint)
	require.Equal(t, int64(4), replay.seqCursor.Load())
	requireArchiveName(t, idx, "deleted", "")
	requireArchiveName(t, idx, "updated", "new")
}

func TestArchiveWriteThroughFencesSurviveRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	idx, err := NewFeedIndex(path, time.Hour)
	require.NoError(t, err)
	require.NoError(t, idx.UpsertWitnessRecord(ctx, archiveDID, archiveCollection, "updated", "", json.RawMessage(`{"name":"local"}`)))
	require.NoError(t, idx.DeleteWitnessRecord(ctx, archiveDID, archiveCollection, "deleted"))
	require.NoError(t, idx.UpdateWitnessRecord(ctx, archiveDID, archiveCollection, "missing", json.RawMessage(`{"name":"local"}`)))
	require.NoError(t, idx.Close())
	idx, err = NewFeedIndex(path, time.Hour)
	require.NoError(t, err)
	defer idx.Close()
	endpoint, _ := archiveFixture(t,
		archiveCommit("updated", "update", 100, archiveTime, "old"),
		archiveCommit("deleted", "create", 100, archiveTime+1, "old"),
		archiveCommit("missing", "create", 100, archiveTime+2, "old"))
	replayFixture(t, idx, endpoint)
	requireArchiveName(t, idx, "updated", "local")
	requireArchiveName(t, idx, "deleted", "")
	requireArchiveName(t, idx, "missing", "")
}

func TestArchiveProjectionFailureRetainsCheckpointForRetry(t *testing.T) {
	idx := newTestIndex(t)
	endpoint, _ := archiveFixture(t, archiveCommit("fresh", "create", 1, archiveTime, "fresh"))
	_, err := idx.db.Exec(`CREATE TRIGGER reject_archive BEFORE INSERT ON records BEGIN SELECT RAISE(ABORT,'test projection failure'); END`)
	require.NoError(t, err)
	failed, err := NewConsumer(&Config{Endpoints: []string{endpoint}, APIKey: "test-key", WantedCollections: []string{archiveCollection}}, idx)
	require.NoError(t, err)
	defer failed.Stop()
	require.ErrorContains(t, failed.replayArchive(t.Context()), "test projection failure")
	require.Zero(t, failed.seqCursor.Load())
	require.Zero(t, failed.cursor.Load())
	saved, err := idx.GetSeqCursor(context.Background())
	require.NoError(t, err)
	require.Zero(t, saved)
	_, err = idx.db.Exec(`DROP TRIGGER reject_archive`)
	require.NoError(t, err)
	retried := replayFixture(t, idx, endpoint)
	require.Equal(t, int64(1), retried.seqCursor.Load())
	requireArchiveName(t, idx, "fresh", "fresh")
}

func TestArchiveCompletesHandoffAfterRestartWithoutMoreEvents(t *testing.T) {
	idx := newTestIndex(t)
	ctx := t.Context()
	require.NoError(t, idx.setArchiveCheckpoint(ctx, 1, archiveTime))
	cursor, err := idx.GetCursor(ctx)
	require.NoError(t, err)
	require.Zero(t, cursor)
	endpoint, _ := archiveFixture(t, archiveCommit("prior", "create", 1, archiveTime, "prior"))
	replayFixture(t, idx, endpoint)
	cursor, err = idx.GetCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, archiveTime, cursor)
}

func TestArchiveResumesAtEqualTimestampAfterRestart(t *testing.T) {
	idx := newTestIndex(t)
	ctx := t.Context()
	require.NoError(t, idx.setArchiveCheckpoint(ctx, 1, archiveTime))
	endpoint, _ := archiveFixture(t, archiveCommit("prior", "create", 1, archiveTime, "prior"), archiveCommit("next", "create", 2, archiveTime, "next"))
	replayFixture(t, idx, endpoint)
	requireArchiveName(t, idx, "next", "next")
	cursor, err := idx.GetCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, archiveTime, cursor)
}

func TestArchiveRetriesMissingSegmentBeforeLive(t *testing.T) {
	idx := newTestIndex(t)
	first := archiveSegment(t, 1, archiveCommit("first", "create", 1, archiveTime, "first"))
	later := archiveSegment(t, 2, archiveCommit("later", "create", 2, archiveTime+1, "later"))
	var plans, throttles atomic.Int32
	live := make(chan int64, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/network.bsky.jetstream.planSnapshot":
			plans.Add(1)
			var req struct {
				Kinds, Collections []string
				AfterSeq           int64
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, []string{"commit"}, req.Kinds)
			assert.Equal(t, []string{archiveCollection}, req.Collections)
			assert.Zero(t, req.AfterSeq)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"plannedThroughSeq":2,"sealedTipSeq":2,"segments":[
                {"name":"first.jss","index":0,"checksum":"aaaaaaaaaaaaaaaa","minSeq":1,"maxSeq":1,"mode":"segment"},
                {"name":"later.jss","index":1,"checksum":"bbbbbbbbbbbbbbbb","minSeq":2,"maxSeq":2,"mode":"segment"}],
                "stats":{"segmentsExamined":2,"segmentsMatched":2,"blocksMatched":2,"entries":2}}`)
		case "/xrpc/network.bsky.jetstream.getSegment":
			name := r.URL.Query().Get("name")
			if name == "first.jss" && plans.Load() == 1 {
				throttles.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":"RateLimitExceeded","message":"byte limit exceeded"}`)
				return
			}
			data := later
			if name == "first.jss" {
				data = first
			}
			http.ServeContent(w, r, name, time.Unix(1730000000, 0), bytes.NewReader(data))
		case "/xrpc/network.bsky.jetstream.subscribeEvents":
			seq, err := idx.GetSeqCursor(t.Context())
			if err != nil {
				t.Error(err)
			}
			select {
			case live <- seq:
			default:
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := NewConsumer(&Config{Endpoints: []string{srv.URL}, APIKey: "test-key", WantedCollections: []string{archiveCollection}}, idx)
	require.NoError(t, err)
	defer c.Stop()
	c.Start(t.Context())
	select {
	case seq := <-live:
		require.Equal(t, int64(2), seq)
	case <-time.After(10 * time.Second):
		t.Fatal("no live connection after retry")
	}
	require.Positive(t, throttles.Load())
	require.Equal(t, int32(2), plans.Load())
	requireArchiveName(t, idx, "first", "first")
	requireArchiveName(t, idx, "later", "later")
}
