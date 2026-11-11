package firehose

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tangled.org/arabica.social/arabica/internal/recordindex"
)

type invalidRemoteProjection struct {
	reason string
}

func (e *invalidRemoteProjection) Error() string { return e.reason }

func (r *remoteImporter) project(ctx context.Context, tx *sql.Tx, record recordindex.Record) error {
	if record.Action == "delete" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM remote_quarantine WHERE source=? AND uri=?`, r.source, record.URI()); err != nil {
			return err
		}
	}
	return projectRecord(ctx, tx, record)
}

func projectRecord(ctx context.Context, tx *sql.Tx, record recordindex.Record) error {
	uri := record.URI()
	like := strings.HasSuffix(record.Collection, ".like")
	comment := strings.HasSuffix(record.Collection, ".comment")
	var body struct {
		Subject struct {
			URI string `json:"uri"`
		} `json:"subject"`
		Parent struct {
			URI string `json:"uri"`
		} `json:"parent"`
		Text      string `json:"text"`
		CreatedAt string `json:"createdAt"`
	}
	if record.Action != "delete" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(record.Value, &fields); err != nil {
			return &invalidRemoteProjection{reason: "invalid record object"}
		}
		_ = json.Unmarshal(fields["createdAt"], &body.CreatedAt)
		if like || comment {
			if err := json.Unmarshal(fields["subject"], &body.Subject); err != nil || parseTargetDID(body.Subject.URI) == "" {
				return &invalidRemoteProjection{reason: "invalid social subject"}
			}
		}
		if comment {
			if err := json.Unmarshal(fields["parent"], &body.Parent); len(fields["parent"]) > 0 && err != nil {
				return &invalidRemoteProjection{reason: "invalid comment parent"}
			}
			if body.Parent.URI != "" && parseTargetDID(body.Parent.URI) == "" {
				return &invalidRemoteProjection{reason: "invalid comment parent"}
			}
			if err := json.Unmarshal(fields["text"], &body.Text); len(fields["text"]) > 0 && err != nil {
				return &invalidRemoteProjection{reason: "invalid comment text"}
			}
		}
	}
	if like || comment {
		table, types := "likes", "'like'"
		if comment {
			table, types = "comments", "'comment','comment_reply'"
		}
		if record.Action == "delete" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM notifications WHERE actor_did=? AND type IN (`+types+`) AND subject_uri IN (SELECT subject_uri FROM `+table+` WHERE actor_did=? AND rkey=?)`, record.DID, record.DID, record.RKey); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM notifications WHERE actor_did=? AND type IN (`+types+`) AND subject_uri IN (SELECT subject_uri FROM `+table+` WHERE actor_did=? AND rkey=? AND subject_uri<>?)`, record.DID, record.DID, record.RKey, body.Subject.URI); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE actor_did=? AND rkey=?`, record.DID, record.RKey); err != nil {
			return err
		}
	}
	if record.Action == "delete" {
		_, err := tx.ExecContext(ctx, `DELETE FROM records WHERE uri=?`, uri)
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	created := body.CreatedAt
	if parsed, err := time.Parse(time.RFC3339Nano, created); err == nil {
		created = parsed.UTC().Format(time.RFC3339Nano)
	} else {
		created = now
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records(uri,did,collection,rkey,record,cid,indexed_at,created_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(uri) DO UPDATE SET record=excluded.record,cid=excluded.cid,indexed_at=excluded.indexed_at,created_at=excluded.created_at`, uri, record.DID, record.Collection, record.RKey, string(record.Value), record.CID, now, created); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO known_dids(did) VALUES(?)`, record.DID); err != nil {
		return err
	}
	if like {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO likes(subject_uri,actor_did,rkey) VALUES(?,?,?)`, body.Subject.URI, record.DID, record.RKey); err != nil {
			return err
		}
	}
	if comment {
		parentRKey := ""
		if body.Parent.URI != "" {
			parts := strings.Split(body.Parent.URI, "/")
			parentRKey = parts[len(parts)-1]
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO comments(actor_did,rkey,subject_uri,parent_uri,parent_rkey,cid,text,created_at) VALUES(?,?,?,?,?,?,?,?)`, record.DID, record.RKey, body.Subject.URI, body.Parent.URI, parentRKey, record.CID, body.Text, created); err != nil {
			return err
		}
	}
	if !record.Live {
		return nil
	}
	notify := func(target, typ string) error {
		if target == "" || target == record.DID {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO notifications(id,target_did,type,actor_did,subject_uri,created_at) VALUES(?,?,?,?,?,?)`, fmt.Sprintf("%s:%s:%s", uri, record.Rev, typ), target, typ, record.DID, body.Subject.URI, now)
		return err
	}
	if like {
		return notify(parseTargetDID(body.Subject.URI), "like")
	}
	if comment {
		target := parseTargetDID(body.Subject.URI)
		if err := notify(target, "comment"); err != nil {
			return err
		}
		parent := parseTargetDID(body.Parent.URI)
		if parent != target {
			return notify(parent, "comment_reply")
		}
	}
	return nil
}

// projectRecordWithoutSocial indexes a record body while skipping its social
// projection, after clearing any prior social rows and notifications for the
// URI. The Jetstream path uses it for records that fail projection validation
// so one malformed record never fails or blocks the stream.
func projectRecordWithoutSocial(ctx context.Context, tx *sql.Tx, record recordindex.Record) error {
	deletion := record
	deletion.Action = "delete"
	if err := projectRecord(ctx, tx, deletion); err != nil {
		return err
	}
	var fields struct {
		CreatedAt string `json:"createdAt"`
	}
	_ = json.Unmarshal(record.Value, &fields)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	created := now
	if parsed, err := time.Parse(time.RFC3339Nano, fields.CreatedAt); err == nil {
		created = parsed.UTC().Format(time.RFC3339Nano)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records(uri,did,collection,rkey,record,cid,indexed_at,created_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(uri) DO UPDATE SET record=excluded.record,cid=excluded.cid,indexed_at=excluded.indexed_at,created_at=excluded.created_at`, record.URI(), record.DID, record.Collection, record.RKey, string(record.Value), record.CID, now, created); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO known_dids(did) VALUES(?)`, record.DID)
	return err
}

func (r *remoteImporter) reconcile(ctx context.Context, p remoteProgress) (bool, error) {
	rows, err := r.index.db.QueryContext(ctx, `SELECT did,collection,rkey,rev FROM remote_records WHERE source=? AND seen<>? LIMIT ?`, r.source, p.generation, recordindex.MaxPageSize)
	if err != nil {
		return false, err
	}
	var absent []recordindex.Record
	for rows.Next() {
		var rec recordindex.Record
		if err = rows.Scan(&rec.DID, &rec.Collection, &rec.RKey, &rec.Rev); err != nil {
			rows.Close()
			return false, err
		}
		rec.Action = "delete"
		absent = append(absent, rec)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(absent) == 0 {
		p.cursor = p.watermark
		p.watermark = ""
		p.phase = "changes"
		if err = r.applyPage(ctx, nil, p); err != nil {
			return false, err
		}
		if err = r.repairExplore(ctx); err != nil {
			return false, err
		}
		r.index.SetReady(true)
		return true, nil
	}
	tx, err := r.index.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE remote_mode SET importing=1 WHERE id=1`); err != nil {
		return false, err
	}
	for _, rec := range absent {
		var fences int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM remote_fences WHERE uri=?`, rec.URI()).Scan(&fences); err != nil {
			return false, err
		}
		if fences == 0 {
			if err = r.project(ctx, tx, rec); err != nil {
				return false, err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE remote_records SET seen=?,action='absent' WHERE source=? AND uri=?`, p.generation, r.source, rec.URI()); err != nil {
			return false, err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES('explore_dirty','1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE remote_mode SET importing=0 WHERE id=1`); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (r *remoteImporter) repairExplore(ctx context.Context) error {
	if !r.index.ExploreReadiness(ctx).Dirty {
		return nil
	}
	tx, err := r.index.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"explore_values", "explore_documents"} {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	after := ""
	for {
		rows, err := r.index.db.QueryContext(ctx, `SELECT uri FROM records WHERE uri>? ORDER BY uri LIMIT ?`, after, recordindex.MaxPageSize)
		if err != nil {
			return err
		}
		var uris []string
		for rows.Next() {
			var uri string
			if err = rows.Scan(&uri); err != nil {
				rows.Close()
				return err
			}
			uris = append(uris, uri)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(uris) == 0 {
			break
		}
		for _, uri := range uris {
			if err = r.index.reindexExploreRecord(ctx, uri); err != nil {
				return err
			}
		}
		after = uris[len(uris)-1]
	}
	_, err = r.index.db.ExecContext(ctx, `DELETE FROM meta WHERE key IN ('explore_dirty','explore_last_error')`)
	return err
}

func (s *witnessRecordStorage) remoteWitnessMutation(ctx context.Context, did, collection, rkey string, body json.RawMessage, deleted bool) error {
	uri := "at://" + did + "/" + collection + "/" + rkey
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO remote_fences(uri,record,deleted,rev) VALUES(?,?,?,COALESCE((SELECT MAX(rev) FROM remote_records WHERE uri=?),''))`, uri, string(body), deleted, uri); err != nil {
		return err
	}
	if deleted {
		_, err = tx.ExecContext(ctx, `DELETE FROM records WHERE uri=?`, uri)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE records SET record=?,indexed_at=? WHERE uri=?`, string(body), time.Now().UTC().Format(time.RFC3339Nano), uri)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
