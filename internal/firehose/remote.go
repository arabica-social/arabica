package firehose

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/rs/zerolog/log"
	"tangled.org/arabica.social/arabica/internal/metrics"
	"tangled.org/arabica.social/arabica/internal/recordindex"
)

type recordSource interface {
	Snapshot(context.Context, string) (recordindex.SnapshotPage, error)
	Changes(context.Context, string) (recordindex.ChangesPage, error)
}

type remoteImporter struct {
	index     *FeedIndex
	client    recordSource
	source    string
	wanted    map[string]struct{}
	connected atomic.Bool
	cancel    context.CancelFunc
	done      chan struct{}
	stop      sync.Once
}

type remoteProgress struct {
	cursor, next, watermark, phase string
	generation                     int64
}

const remoteSchema = `
CREATE TABLE IF NOT EXISTS remote_sources(source TEXT PRIMARY KEY, cursor TEXT NOT NULL DEFAULT '', next TEXT NOT NULL DEFAULT '', watermark TEXT NOT NULL DEFAULT '', phase TEXT NOT NULL DEFAULT 'snapshot', generation INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS remote_records(source TEXT NOT NULL, uri TEXT NOT NULL, did TEXT NOT NULL, collection TEXT NOT NULL, rkey TEXT NOT NULL, rev TEXT NOT NULL, action TEXT NOT NULL, seen INTEGER NOT NULL, PRIMARY KEY(source,uri));
CREATE TABLE IF NOT EXISTS remote_quarantine(source TEXT NOT NULL, uri TEXT NOT NULL, rev TEXT NOT NULL, reason TEXT NOT NULL, quarantined_at TEXT NOT NULL, PRIMARY KEY(source,uri));
CREATE INDEX IF NOT EXISTS remote_records_seen ON remote_records(source,seen);
CREATE TABLE IF NOT EXISTS remote_fences(uri TEXT PRIMARY KEY, record TEXT NOT NULL, deleted INTEGER NOT NULL, rev TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS remote_mode(id INTEGER PRIMARY KEY CHECK(id=1), importing INTEGER NOT NULL DEFAULT 0);
INSERT OR IGNORE INTO remote_mode(id,importing) VALUES(1,0);
CREATE TRIGGER IF NOT EXISTS remote_fence_insert AFTER INSERT ON records WHEN (SELECT importing FROM remote_mode WHERE id=1)=0 BEGIN
 INSERT OR REPLACE INTO remote_fences(uri,record,deleted,rev) VALUES(NEW.uri,NEW.record,0,COALESCE((SELECT MAX(rev) FROM remote_records WHERE uri=NEW.uri),'')); END;
CREATE TRIGGER IF NOT EXISTS remote_fence_update AFTER UPDATE ON records WHEN (SELECT importing FROM remote_mode WHERE id=1)=0 BEGIN
 INSERT OR REPLACE INTO remote_fences(uri,record,deleted,rev) VALUES(NEW.uri,NEW.record,0,COALESCE((SELECT MAX(rev) FROM remote_records WHERE uri=NEW.uri),'')); END;
CREATE TRIGGER IF NOT EXISTS remote_fence_delete AFTER DELETE ON records WHEN (SELECT importing FROM remote_mode WHERE id=1)=0 BEGIN
 INSERT OR REPLACE INTO remote_fences(uri,record,deleted,rev) VALUES(OLD.uri,'',1,COALESCE((SELECT MAX(rev) FROM remote_records WHERE uri=OLD.uri),'')); END;
`

// NewRemoteConsumer consumes a retained record index instead of Jetstream.
func NewRemoteConsumer(config *Config, index *FeedIndex, client *recordindex.Client, source string) (*Consumer, error) {
	return newRemoteConsumer(config, index, client, source)
}

func newRemoteConsumer(config *Config, index *FeedIndex, client recordSource, source string) (*Consumer, error) {
	if _, err := index.db.Exec(remoteSchema); err != nil {
		return nil, fmt.Errorf("initialize remote projection: %w", err)
	}
	if _, err := index.db.Exec(`INSERT OR IGNORE INTO remote_sources(source) VALUES(?)`, source); err != nil {
		return nil, err
	}
	index.witness.remote = true
	if _, err := index.db.Exec(`UPDATE remote_mode SET importing=0 WHERE id=1`); err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(config.WantedCollections))
	for _, collection := range config.WantedCollections {
		wanted[collection] = struct{}{}
	}
	return &Consumer{config: config, index: index, remote: &remoteImporter{index: index, client: client, source: source, wanted: wanted}}, nil
}

func (r *remoteImporter) start(ctx context.Context) {
	ctx, r.cancel = context.WithCancel(ctx)
	r.done = make(chan struct{})
	go func() { defer close(r.done); r.run(ctx) }()
}

func (r *remoteImporter) run(ctx context.Context) {
	delay := time.Second
	defer func() { r.connected.Store(false); metrics.FirehoseConnectionState.Set(0) }()
	for ctx.Err() == nil {
		more, err := r.step(ctx)
		if err != nil {
			r.connected.Store(false)
			metrics.FirehoseConnectionState.Set(0)
			log.Warn().Msg("record index import failed; retaining local projection and retrying")
			if !remoteWait(ctx, delay) {
				return
			}
			if delay < 30*time.Second {
				delay *= 2
			}
			continue
		}
		r.connected.Store(true)
		metrics.FirehoseConnectionState.Set(1)
		delay = time.Second
		if !more && !remoteWait(ctx, time.Second) {
			return
		}
	}
}

func remoteWait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *remoteImporter) progress(ctx context.Context) (remoteProgress, error) {
	var p remoteProgress
	err := r.index.db.QueryRowContext(ctx, `SELECT cursor,next,watermark,phase,generation FROM remote_sources WHERE source=?`, r.source).Scan(&p.cursor, &p.next, &p.watermark, &p.phase, &p.generation)
	return p, err
}

func (r *remoteImporter) step(ctx context.Context) (bool, error) {
	p, err := r.progress(ctx)
	if err != nil {
		return false, err
	}
	if p.phase == "reconcile" {
		return r.reconcile(ctx, p)
	}
	if p.phase == "snapshot" {
		page, err := r.client.Snapshot(ctx, p.next)
		if err != nil {
			return false, r.recoverCursor(ctx, err)
		}
		if len(page.Records) > recordindex.MaxPageSize || (page.Next != "" && len(page.Records) == 0) || page.Cursor == "" || (p.watermark != "" && page.Cursor != p.watermark) || (page.Next != "" && page.Next == p.next) {
			return false, errors.New("invalid snapshot page")
		}
		for i := range page.Records {
			page.Records[i].Live = false
		}
		p.watermark = page.Cursor
		p.next = page.Next
		if page.Next == "" {
			p.phase = "reconcile"
		}
		return true, r.applyPage(ctx, page.Records, p)
	}
	page, err := r.client.Changes(ctx, p.cursor)
	if err != nil {
		return false, r.recoverCursor(ctx, err)
	}
	if len(page.Changes) > recordindex.MaxPageSize || page.Cursor == "" || (page.HasMore && (page.Cursor == p.cursor || len(page.Changes) == 0)) {
		return false, errors.New("invalid changes page")
	}
	records := make([]recordindex.Record, 0, len(page.Changes))
	for _, change := range page.Changes {
		records = append(records, change.Record)
	}
	p.cursor = page.Cursor
	if err := r.applyPage(ctx, records, p); err != nil {
		return false, err
	}
	if !page.HasMore {
		if err := r.repairExplore(ctx); err != nil {
			return false, err
		}
		r.index.SetReady(true)
	}
	return page.HasMore, nil
}

func (r *remoteImporter) recoverCursor(ctx context.Context, err error) error {
	if !errors.Is(err, recordindex.ErrCursorExpired) && !errors.Is(err, recordindex.ErrInvalidCursor) {
		return err
	}
	_, resetErr := r.index.db.ExecContext(ctx, `UPDATE remote_sources SET cursor='',next='',watermark='',phase='snapshot',generation=generation+1 WHERE source=?`, r.source)
	if resetErr != nil {
		return resetErr
	}
	r.index.SetReady(false)
	return err
}

func (r *remoteImporter) saveProgress(ctx context.Context, tx *sql.Tx, p remoteProgress) error {
	_, err := tx.ExecContext(ctx, `UPDATE remote_sources SET cursor=?,next=?,watermark=?,phase=?,generation=? WHERE source=?`, p.cursor, p.next, p.watermark, p.phase, p.generation, r.source)
	return err
}

func (r *remoteImporter) applyPage(ctx context.Context, records []recordindex.Record, p remoteProgress) error {
	tx, err := r.index.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE remote_mode SET importing=1 WHERE id=1`); err != nil {
		return err
	}
	var rejected []remoteRejection
	for _, record := range records {
		if err = r.apply(ctx, tx, record, p.generation, &rejected); err != nil {
			return err
		}
	}
	if len(records) > 0 {
		if _, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES('explore_dirty','1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return err
		}
	}
	if err = r.saveProgress(ctx, tx, p); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE remote_mode SET importing=0 WHERE id=1`); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, rejection := range rejected {
		log.Warn().Str("source", r.source).Str("uri", rejection.uri).Str("rev", rejection.rev).Str("reason", rejection.reason).Msg("invalid remote record revision excluded from projection")
	}
	return nil
}

type remoteRejection struct {
	uri, rev, reason string
}

func (r *remoteImporter) validate(record recordindex.Record) error {
	if _, ok := r.wanted[record.Collection]; !ok {
		return errors.New("unexpected record collection")
	}
	if _, err := syntax.ParseDID(record.DID); err != nil {
		return errors.New("invalid record DID")
	}
	if _, err := syntax.ParseRecordKey(record.RKey); err != nil {
		return errors.New("invalid record key")
	}
	if _, err := syntax.ParseTID(record.Rev); err != nil {
		return errors.New("invalid record revision")
	}
	if _, err := syntax.ParseNSID(record.Collection); err != nil {
		return errors.New("invalid record collection")
	}
	switch record.Action {
	case "create", "update":
		var body map[string]json.RawMessage
		if len(record.Value) > recordindex.MaxRecordBytes || json.Unmarshal(record.Value, &body) != nil || body == nil {
			return errors.New("invalid record body")
		}
		if value, ok := body["$type"]; ok {
			var typ string
			if json.Unmarshal(value, &typ) != nil || typ != record.Collection {
				return errors.New("record type mismatch")
			}
		}
	case "delete":
	default:
		return errors.New("invalid record action")
	}
	return nil
}

func (r *remoteImporter) apply(ctx context.Context, tx *sql.Tx, record recordindex.Record, generation int64, rejected *[]remoteRejection) error {
	if err := r.validate(record); err != nil {
		return err
	}
	uri := record.URI()
	var prior, priorAction string
	err := tx.QueryRowContext(ctx, `SELECT rev,action FROM remote_records WHERE source=? AND uri=?`, r.source, uri).Scan(&prior, &priorAction)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO remote_records(source,uri,did,collection,rkey,rev,action,seen) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(source,uri) DO UPDATE SET seen=excluded.seen`, r.source, uri, record.DID, record.Collection, record.RKey, record.Rev, record.Action, generation); err != nil {
		return err
	}
	if prior != "" && (record.Rev < prior || (record.Rev == prior && priorAction != "absent")) {
		return nil
	}
	var fenceBody, fenceRev string
	var deleted int
	err = tx.QueryRowContext(ctx, `SELECT record,deleted,rev FROM remote_fences WHERE uri=?`, uri).Scan(&fenceBody, &deleted, &fenceRev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		matches := record.Action == "delete" && deleted == 1
		if record.Action != "delete" && deleted == 0 {
			var a, b any
			matches = json.Unmarshal([]byte(fenceBody), &a) == nil && json.Unmarshal(record.Value, &b) == nil && reflect.DeepEqual(a, b)
		}
		if record.Rev <= fenceRev || !matches {
			return nil
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM remote_fences WHERE uri=?`, uri); err != nil {
			return err
		}
	}
	if err = r.project(ctx, tx, record); err != nil {
		var invalid *invalidRemoteProjection
		if !errors.As(err, &invalid) {
			return err
		}
		deletion := record
		deletion.Action = "delete"
		if err = r.project(ctx, tx, deletion); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO remote_quarantine(source,uri,rev,reason,quarantined_at) VALUES(?,?,?,?,?) ON CONFLICT(source,uri) DO UPDATE SET rev=excluded.rev,reason=excluded.reason,quarantined_at=excluded.quarantined_at`, r.source, uri, record.Rev, invalid.reason, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		*rejected = append(*rejected, remoteRejection{uri: uri, rev: record.Rev, reason: invalid.reason})
	} else if _, err = tx.ExecContext(ctx, `DELETE FROM remote_quarantine WHERE source=? AND uri=?`, r.source, uri); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE remote_records SET rev=?,action=? WHERE source=? AND uri=?`, record.Rev, record.Action, r.source, uri)
	return err
}
