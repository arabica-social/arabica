package firehose

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"tangled.org/arabica.social/arabica/internal/lexicons"
	"tangled.org/arabica.social/arabica/internal/recordindex"
)

func (idx *FeedIndex) fenceArchive(ctx context.Context, did, collection, rkey string) error {
	_, err := idx.db.ExecContext(ctx, `INSERT INTO jetstream_record_state(uri,local) VALUES(?,1) ON CONFLICT(uri) DO UPDATE SET local=1`, "at://"+did+"/"+collection+"/"+rkey)
	return err
}

func (c *Consumer) orderedCommit(event JetstreamEvent) error {
	c.index.ingestionMu.Lock()
	defer c.index.ingestionMu.Unlock()
	ctx := context.Background()
	commit := event.Commit
	uri := "at://" + event.DID + "/" + commit.Collection + "/" + commit.RKey
	var rev string
	var eventTime int64
	var local bool
	tx, err := c.index.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT rev,time_us,local FROM jetstream_record_state WHERE uri=?`, uri).Scan(&rev, &eventTime, &local)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	replay := c.replaying.Load()
	if replay && local {
		return nil
	}
	if rev != "" && commit.Rev != "" {
		if commit.Rev < rev || (replay && commit.Rev == rev) {
			return nil
		}
	} else if event.TimeUS > 0 && eventTime > event.TimeUS {
		return nil
	}
	if replay && err == sql.ErrNoRows {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM records WHERE uri=?)`, uri).Scan(&exists); err != nil {
			return err
		}
		// Existing projections have no recoverable repository revision on upgrade.
		if exists {
			return nil
		}
	}
	if commit.Operation != "create" && commit.Operation != "update" && commit.Operation != "delete" {
		return nil
	}
	if commit.Operation != "delete" && commit.Record == nil {
		return nil
	}
	var oldBody string
	err = tx.QueryRowContext(ctx, `SELECT record FROM records WHERE uri=?`, uri).Scan(&oldBody)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	record := recordindex.Record{DID: event.DID, Collection: commit.Collection, RKey: commit.RKey, CID: commit.CID, Rev: commit.Rev, Action: commit.Operation, Value: commit.Record, Live: !replay}
	if err := projectRecord(ctx, tx, record); err != nil {
		var invalid *invalidRemoteProjection
		if !errors.As(err, &invalid) {
			return err
		}
		log.Warn().Str("uri", uri).Str("rev", commit.Rev).Str("reason", invalid.reason).Msg("firehose: record failed projection validation; indexing record body only")
		if err := projectRecordWithoutSocial(ctx, tx, record); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO jetstream_record_state(uri,rev,time_us,local) VALUES(?,?,?,0) ON CONFLICT(uri) DO UPDATE SET rev=excluded.rev,time_us=excluded.time_us,local=0`, uri, commit.Rev, event.TimeUS)
	if err != nil {
		return fmt.Errorf("persist record ordering: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO jetstream_explore_pending(uri) VALUES(?)`, uri); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = c.index.refreshCommitExplore(ctx, uri, commit.Collection, json.RawMessage(oldBody), commit.Record); err != nil {
		c.index.markExploreDirty(ctx, err)
		return nil
	}
	if _, err = c.index.db.ExecContext(ctx, `DELETE FROM jetstream_explore_pending WHERE uri=?`, uri); err != nil {
		log.Warn().Err(err).Str("uri", uri).Msg("firehose: failed to clear explore pending marker")
	}
	return nil
}

func (idx *FeedIndex) refreshCommitExplore(ctx context.Context, uri, collection string, oldBody, newBody json.RawMessage) error {
	if err := idx.reindexExploreRecord(ctx, uri); err != nil {
		return err
	}
	if err := idx.reindexExploreDependents(ctx, uri, collection); err != nil {
		return err
	}
	for _, body := range []json.RawMessage{oldBody, newBody} {
		if len(body) == 0 {
			continue
		}
		if ref := exploreSourceRef(body); ref != "" {
			if err := idx.refreshExploreStats(ctx, ref); err != nil {
				return err
			}
		}
		if collection == idx.recordTypeToNSID[lexicons.RecordTypeBrew] {
			if err := idx.reindexExploreBrewReferences(ctx, body); err != nil {
				return err
			}
		}
		if strings.HasSuffix(collection, ".like") || strings.HasSuffix(collection, ".comment") {
			var social struct {
				Subject struct {
					URI string `json:"uri"`
				} `json:"subject"`
			}
			if json.Unmarshal(body, &social) == nil && social.Subject.URI != "" {
				if err := idx.refreshExploreStats(ctx, social.Subject.URI); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (idx *FeedIndex) repairPendingJetstreamExplore(ctx context.Context) error {
	var pending bool
	if err := idx.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jetstream_explore_pending)`).Scan(&pending); err != nil {
		return err
	}
	if !pending {
		return nil
	}
	if err := idx.RebuildExploreIndex(ctx); err != nil {
		return err
	}
	_, err := idx.db.ExecContext(ctx, `DELETE FROM jetstream_explore_pending`)
	return err
}
