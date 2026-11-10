package recordindex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

const testCollection = "social.arabica.alpha.bean"
const testCID = "bafyreiaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func testStore(t *testing.T, retention int) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "index.sqlite"), []string{testCollection}, retention)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func testRecord(key string, rev uint64) Record {
	return Record{DID: "did:plc:abcdefghijklmnopqrstuvwx", Collection: testCollection, RKey: key, CID: testCID, Rev: syntax.NewTIDFromInteger(rev).String(), Action: "create", Live: true, Value: json.RawMessage(`{"$type":"` + testCollection + `","name":"coffee"}`)}
}
func apply(t *testing.T, s *Store, r Record) {
	t.Helper()
	if err := s.Apply(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}
func snapshot(t *testing.T, s *Store, next string, limit int) SnapshotPage {
	t.Helper()
	p, e := s.Snapshot(context.Background(), next, limit)
	if e != nil {
		t.Fatal(e)
	}
	return p
}

func TestSnapshotConsistentAcrossUpdatesAndDeletes(t *testing.T) {
	s := testStore(t, 20)
	ctx := context.Background()
	for i, key := range []string{"a", "b", "c"} {
		apply(t, s, testRecord(key, uint64(i+1)))
	}
	first := snapshot(t, s, "", 1)
	if len(first.Records) != 1 || first.Next == "" || first.Records[0].Live {
		t.Fatalf("bad first page: %+v", first)
	}
	b := testRecord("b", 4)
	b.Action = "update"
	b.Value = json.RawMessage(`{"$type":"` + testCollection + `","name":"new"}`)
	apply(t, s, b)
	c := testRecord("c", 5)
	c.Action = "delete"
	c.CID = ""
	c.Value = nil
	apply(t, s, c)
	apply(t, s, testRecord("d", 6))
	second := snapshot(t, s, first.Next, 1)
	third := snapshot(t, s, second.Next, 1)
	if second.Records[0].Rev != testRecord("b", 2).Rev || third.Records[0].RKey != "c" || third.Next != "" || second.Cursor != first.Cursor || third.Cursor != first.Cursor {
		t.Fatal("snapshot changed between pages")
	}
	changes, err := s.Changes(ctx, first.Cursor, 1)
	if err != nil || !changes.HasMore || len(changes.Changes) != 1 {
		t.Fatalf("%+v %v", changes, err)
	}
	changes, err = s.Changes(ctx, changes.Cursor, 200)
	if err != nil || changes.HasMore || len(changes.Changes) != 2 || changes.Changes[0].Record.Action != "delete" {
		t.Fatalf("%+v %v", changes, err)
	}
	current := snapshot(t, s, "", 200)
	if len(current.Records) != 3 || current.Records[2].RKey != "d" {
		t.Fatal(current)
	}
}

func TestRevisionGuardRetentionAndAnchors(t *testing.T) {
	s := testStore(t, 2)
	ctx := context.Background()
	apply(t, s, testRecord("anchor", 1))
	apply(t, s, testRecord("b", 2))
	original := snapshot(t, s, "", 1)
	del := testRecord("b", 3)
	del.Action = "delete"
	del.CID = ""
	del.Value = nil
	apply(t, s, del)
	apply(t, s, testRecord("b", 2))
	apply(t, s, del)
	events, err := s.Changes(ctx, original.Cursor, 200)
	if err != nil || len(events.Changes) != 1 {
		t.Fatalf("%+v %v", events, err)
	}
	apply(t, s, testRecord("c", 4))
	if _, err = s.Snapshot(ctx, original.Next, 1); err != nil {
		t.Fatal("floor snapshot must remain valid", err)
	}
	apply(t, s, testRecord("d", 5))
	if _, err = s.Snapshot(ctx, original.Next, 1); !errors.Is(err, ErrCursorExpired) {
		t.Fatal(err)
	}
	if _, err = s.Changes(ctx, original.Cursor, 200); !errors.Is(err, ErrCursorExpired) {
		t.Fatal(err)
	}
	apply(t, s, testRecord("b", 2))
	p := snapshot(t, s, "", 200)
	if len(p.Records) != 3 || p.Records[0].RKey != "anchor" {
		t.Fatal(p)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM changes").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	if err = s.db.QueryRow("SELECT count(*) FROM versions").Scan(&count); err != nil || count > 6 {
		t.Fatal(count, err)
	}
}

func TestRestartIndependentConsumersAndReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	s, err := Open(path, []string{testCollection}, 20)
	if err != nil {
		t.Fatal(err)
	}
	a := snapshot(t, s, "", 200)
	b := snapshot(t, s, "", 200)
	apply(t, s, testRecord("a", 1))
	s.Close()
	s, err = Open(path, []string{testCollection}, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, cursor := range []string{a.Cursor, b.Cursor} {
		p, e := s.Changes(ctx, cursor, 200)
		if e != nil || len(p.Changes) != 1 {
			t.Fatal(p, e)
		}
	}
	reset := testStore(t, 20)
	if _, err = reset.Changes(ctx, a.Cursor, 200); !errors.Is(err, ErrCursorExpired) {
		t.Fatal(err)
	}
}

func TestInvalidApplyAndTransactionRollback(t *testing.T) {
	s := testStore(t, 20)
	ctx := context.Background()
	start := snapshot(t, s, "", 200)
	invalid := []Record{}
	for _, modify := range []func(*Record){func(r *Record) { r.DID = "bad" }, func(r *Record) { r.Collection = "other.test.record" }, func(r *Record) { r.RKey = ".." }, func(r *Record) { r.Rev = "bad" }, func(r *Record) { r.CID = "bad" }, func(r *Record) { r.Action = "bad" }, func(r *Record) { r.Value = json.RawMessage(`[]`) }, func(r *Record) { r.Value = json.RawMessage(`{"$type":"wrong"}`) }, func(r *Record) { r.Value = json.RawMessage(strings.Repeat("x", MaxRecordBytes+1)) }} {
		r := testRecord("a", 1)
		modify(&r)
		invalid = append(invalid, r)
	}
	for i, r := range invalid {
		if err := s.Apply(ctx, r); err == nil {
			t.Fatalf("invalid case %d accepted", i)
		}
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_changes BEFORE INSERT ON changes BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, testRecord("a", 1)); err == nil {
		t.Fatal("expected injected failure")
	}
	if p := snapshot(t, s, "", 200); len(p.Records) != 0 || p.Cursor != start.Cursor {
		t.Fatal("partial transaction", p)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_changes"); err != nil {
		t.Fatal(err)
	}
	apply(t, s, testRecord("a", 1))
}

func TestStatsCountsCurrentStateAndWindow(t *testing.T) {
	s := testStore(t, 100)
	for i := uint64(1); i <= 3; i++ {
		apply(t, s, testRecord(fmt.Sprintf("rkey%d", i), i))
	}
	apply(t, s, testRecord("rkey1", 10)) // update, same record
	deleteRecord := testRecord("rkey2", 11)
	deleteRecord.Action = "delete"
	deleteRecord.Value = nil
	deleteRecord.CID = ""
	apply(t, s, deleteRecord)
	stats, err := s.Stats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Records != 2 || stats.Tombstones != 1 {
		t.Fatalf("unexpected record counts: %+v", stats)
	}
	if stats.Collections[testCollection] != 2 {
		t.Fatalf("unexpected per-collection counts: %+v", stats.Collections)
	}
	if stats.ChangesRetained != 5 || stats.Head != 5 || stats.OldestRetained != 1 {
		t.Fatalf("unexpected change window: %+v", stats)
	}
	if stats.Head < stats.Floor {
		t.Fatalf("window bounds inverted: %+v", stats)
	}
}

func TestSchemaVersionIsNotOverwritten(t *testing.T) {
	for _, version := range []int{0, 7} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(fmt.Sprintf("CREATE TABLE unrelated(x); PRAGMA user_version=%d", version))
			if err != nil {
				t.Fatal(err)
			}
			db.Close()
			if s, err := Open(path, []string{testCollection}, 10); err == nil {
				s.Close()
				t.Fatal("unrecognized DB accepted")
			}
		})
	}
}

func TestHTTPAuthenticationCursorsAndLimits(t *testing.T) {
	s := testStore(t, 2)
	server := httptest.NewServer(s.Handler("secret"))
	defer server.Close()
	request := func(path, method, password string) int {
		t.Helper()
		req, _ := http.NewRequest(method, server.URL+path, nil)
		if password != "" {
			req.SetBasicAuth("arabica", password)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{"/health", "/v1/snapshot", "/v1/changes"} {
		if status := request(path, "GET", ""); status != 401 {
			t.Fatal(status)
		}
	}
	if status := request("/v1/snapshot", "GET", "wrong"); status != 401 {
		t.Fatal(status)
	}
	if status := request("/v1/snapshot", "POST", "secret"); status != 405 {
		t.Fatal(status)
	}
	for _, limit := range []string{"0", "-1", "201", "bad"} {
		if status := request("/v1/snapshot?limit="+limit, "GET", "secret"); status != 400 {
			t.Fatal(limit, status)
		}
	}
	if status := request("/v1/changes?cursor=bad", "GET", "secret"); status != 400 {
		t.Fatal(status)
	}
	future := s.encode(pageCursor{Kind: "changes", Position: 100})
	if status := request("/v1/changes?cursor="+future, "GET", "secret"); status != 400 {
		t.Fatal(status)
	}
	initial := snapshot(t, s, "", 200)
	parts := strings.Split(initial.Cursor, ".")
	sig := parts[1]
	if sig[0] == 'A' {
		sig = "B" + sig[1:]
	} else {
		sig = "A" + sig[1:]
	}
	if status := request("/v1/changes?cursor="+parts[0]+"."+sig, "GET", "secret"); status != 400 {
		t.Fatal(status)
	}
	for i := uint64(1); i <= 3; i++ {
		apply(t, s, testRecord("a", i))
	}
	client, err := NewClient(server.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Changes(context.Background(), initial.Cursor); !errors.Is(err, ErrCursorExpired) {
		t.Fatal(err)
	}
	page, err := client.Snapshot(context.Background(), "")
	if err != nil || len(page.Records) != 1 {
		t.Fatal(page, err)
	}
	empty, err := client.Changes(context.Background(), page.Cursor)
	if err != nil || len(empty.Changes) != 0 || empty.Cursor == "" {
		t.Fatal(empty, err)
	}
}
