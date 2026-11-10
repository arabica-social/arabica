package recordindex

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"
	_ "modernc.org/sqlite"
)

type Store struct {
	db          *sql.DB
	collections map[string]bool
	retention   int64
	secret      []byte
}

type pageCursor struct {
	Kind     string `json:"k"`
	Epoch    string `json:"e"`
	Position int64  `json:"p"`
	After    string `json:"a,omitempty"`
}

func Open(path string, collections []string, retention int) (*Store, error) {
	if retention <= 0 {
		return nil, errors.New("retention must be positive")
	}
	allowed := make(map[string]bool, len(collections))
	for _, collection := range collections {
		if _, err := syntax.ParseNSID(collection); err != nil {
			return nil, errors.New("invalid collection")
		}
		allowed[collection] = true
	}
	if len(allowed) == 0 {
		return nil, errors.New("collections required")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open record index: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, collections: allowed, retention: int64(retention)}
	if err = s.initialize(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initialize() error {
	if _, err := s.db.Exec("PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;"); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != 0 && version != 1 {
		return fmt.Errorf("unsupported record index schema %d", version)
	}
	if version == 0 {
		var tables int
		if err = tx.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil {
			return err
		}
		if tables != 0 {
			return errors.New("unrecognized record index database")
		}
		secret := make([]byte, 32)
		if _, err = rand.Read(secret); err != nil {
			return err
		}
		_, err = tx.Exec(`CREATE TABLE metadata (id INTEGER PRIMARY KEY CHECK(id=1), head INTEGER NOT NULL, floor INTEGER NOT NULL, secret BLOB NOT NULL);
CREATE TABLE versions (uri TEXT NOT NULL, position INTEGER NOT NULL, until_position INTEGER NOT NULL, rev TEXT NOT NULL, deleted INTEGER NOT NULL, record BLOB NOT NULL, PRIMARY KEY(uri,position));
CREATE UNIQUE INDEX versions_current ON versions(uri) WHERE until_position=9223372036854775807;
CREATE INDEX versions_until ON versions(until_position);
CREATE INDEX versions_snapshot ON versions(deleted,uri,position,until_position);
CREATE TABLE changes (position INTEGER PRIMARY KEY, record BLOB NOT NULL);
PRAGMA user_version=1;`)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO metadata VALUES(1,0,0,?)", secret); err != nil {
			return err
		}
	}
	if err = tx.QueryRow("SELECT secret FROM metadata WHERE id=1").Scan(&s.secret); err != nil {
		return err
	}
	if len(s.secret) != 32 {
		return errors.New("invalid record index metadata")
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) validate(r Record) error {
	if _, err := syntax.ParseDID(r.DID); err != nil {
		return errors.New("invalid DID")
	}
	if !s.collections[r.Collection] {
		return errors.New("collection not allowed")
	}
	if _, err := syntax.ParseRecordKey(r.RKey); err != nil {
		return errors.New("invalid record key")
	}
	if _, err := syntax.ParseTID(r.Rev); err != nil {
		return errors.New("invalid revision")
	}
	switch r.Action {
	case "delete":
		if r.CID != "" {
			if _, err := syntax.ParseCID(r.CID); err != nil {
				return errors.New("invalid CID")
			}
		}
		if len(r.Value) != 0 {
			return errors.New("delete contains record")
		}
	case "create", "update":
		if _, err := syntax.ParseCID(r.CID); err != nil {
			return errors.New("invalid CID")
		}
		if len(r.Value) > MaxRecordBytes {
			return errors.New("record too large")
		}
		var value map[string]json.RawMessage
		if err := json.Unmarshal(r.Value, &value); err != nil || value == nil {
			return errors.New("record must be an object")
		}
		var typ string
		if json.Unmarshal(value["$type"], &typ) != nil || typ != r.Collection {
			return errors.New("record type mismatch")
		}
	default:
		return errors.New("invalid action")
	}
	return nil
}

func (s *Store) Apply(ctx context.Context, r Record) error {
	if err := s.validate(r); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous string
	err = tx.QueryRowContext(ctx, "SELECT rev FROM versions WHERE uri=? AND until_position=9223372036854775807", r.URI()).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && previous >= r.Rev {
		return nil
	}
	var head int64
	if err = tx.QueryRowContext(ctx, "SELECT head FROM metadata WHERE id=1").Scan(&head); err != nil {
		return err
	}
	head++
	if _, err = tx.ExecContext(ctx, "UPDATE versions SET until_position=? WHERE uri=? AND until_position=9223372036854775807", head, r.URI()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO versions VALUES(?,?,9223372036854775807,?,?,?)", r.URI(), head, r.Rev, r.Action == "delete", raw); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO changes VALUES(?,?)", head, raw); err != nil {
		return err
	}
	floor := max(int64(0), head-s.retention)
	if _, err = tx.ExecContext(ctx, "UPDATE metadata SET head=?,floor=max(floor,?) WHERE id=1", head, floor); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM changes WHERE position<=?", floor); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM versions WHERE until_position<=?", floor); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) cursorEpoch() string {
	digest := sha256.Sum256(s.secret)
	return base64.RawURLEncoding.EncodeToString(digest[:16])
}

func (s *Store) encode(c pageCursor) string {
	c.Epoch = s.cursorEpoch()
	raw, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Store) decode(token, kind string) (pageCursor, error) {
	var c pageCursor
	if len(token) > 4096 {
		return c, ErrInvalidCursor
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return c, ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return c, ErrInvalidCursor
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(sig) != sha256.Size {
		return c, ErrInvalidCursor
	}
	if json.Unmarshal(raw, &c) != nil || c.Kind != kind || c.Position < 0 {
		return c, ErrInvalidCursor
	}
	if c.Epoch != s.cursorEpoch() {
		return c, ErrCursorExpired
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(raw)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return c, ErrInvalidCursor
	}
	return c, nil
}

type Stats struct {
	Records         int64            `json:"records"`
	Tombstones      int64            `json:"tombstones"`
	ChangesRetained int64            `json:"changes_retained"`
	OldestRetained  int64            `json:"oldest_retained"`
	Head            int64            `json:"head"`
	Floor           int64            `json:"floor"`
	Collections     map[string]int64 `json:"collections"`
}

// Stats reports current record counts and the retained change window.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	stats := Stats{Collections: map[string]int64{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return stats, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT head,floor FROM metadata WHERE id=1").Scan(&stats.Head, &stats.Floor); err != nil {
		return stats, err
	}
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(MIN(position),0) FROM changes").Scan(
		&stats.ChangesRetained, &stats.OldestRetained); err != nil {
		return stats, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT uri,deleted FROM versions WHERE until_position=9223372036854775807")
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		var deleted bool
		if err = rows.Scan(&uri, &deleted); err != nil {
			return stats, err
		}
		if deleted {
			stats.Tombstones++
			continue
		}
		stats.Records++
		if parts := strings.SplitN(strings.TrimPrefix(uri, "at://"), "/", 3); len(parts) == 3 {
			stats.Collections[parts[1]]++
		}
	}
	return stats, rows.Err()
}

func bounds(ctx context.Context, tx *sql.Tx, c pageCursor) error {
	var head, floor int64
	if err := tx.QueryRowContext(ctx, "SELECT head,floor FROM metadata WHERE id=1").Scan(&head, &floor); err != nil {
		return err
	}
	if c.Position > head {
		return ErrInvalidCursor
	}
	if c.Position < floor {
		return ErrCursorExpired
	}
	return nil
}

func (s *Store) Snapshot(ctx context.Context, next string, limit int) (SnapshotPage, error) {
	page := SnapshotPage{Records: []Record{}}
	if limit < 1 || limit > MaxPageSize {
		return page, errors.New("invalid page size")
	}
	c := pageCursor{Kind: "snapshot"}
	var err error
	if next != "" {
		c, err = s.decode(next, "snapshot")
		if err != nil {
			return page, err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	if next == "" {
		if err = tx.QueryRowContext(ctx, "SELECT head FROM metadata WHERE id=1").Scan(&c.Position); err != nil {
			return page, err
		}
	}
	if err = bounds(ctx, tx, c); err != nil {
		return page, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT uri,record FROM versions WHERE uri>? AND position<=? AND until_position>? AND deleted=0 ORDER BY uri LIMIT ?`, c.After, c.Position, c.Position, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	last := ""
	bytes := 0
	for rows.Next() {
		var uri string
		var raw []byte
		if err = rows.Scan(&uri, &raw); err != nil {
			return page, err
		}
		if len(page.Records) == limit || bytes+len(raw) > 8<<20 {
			c.After = last
			page.Next = s.encode(c)
			break
		}
		var r Record
		if err = json.Unmarshal(raw, &r); err != nil {
			return page, err
		}
		r.Live = false
		page.Records = append(page.Records, r)
		last = uri
		bytes += len(raw)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	page.Cursor = s.encode(pageCursor{Kind: "changes", Position: c.Position})
	return page, nil
}

func (s *Store) Changes(ctx context.Context, cursor string, limit int) (ChangesPage, error) {
	page := ChangesPage{Changes: []Change{}}
	if limit < 1 || limit > MaxPageSize {
		return page, errors.New("invalid page size")
	}
	c, err := s.decode(cursor, "changes")
	if err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	if err = bounds(ctx, tx, c); err != nil {
		return page, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT position,record FROM changes WHERE position>? ORDER BY position LIMIT ?", c.Position, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	bytes := 0
	for rows.Next() {
		var change Change
		var raw []byte
		if err = rows.Scan(&change.Position, &raw); err != nil {
			return page, err
		}
		if len(page.Changes) == limit || bytes+len(raw) > 8<<20 {
			page.HasMore = true
			break
		}
		if err = json.Unmarshal(raw, &change.Record); err != nil {
			return page, err
		}
		page.Changes = append(page.Changes, change)
		c.Position = change.Position
		bytes += len(raw)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	page.Cursor = s.encode(c)
	return page, nil
}
