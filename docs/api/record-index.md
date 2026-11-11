# Shared record index API

The optional `arabica-index` service retains every indexed Arabica record so
several Arabica instances can import one shared backfill. Tab performs
acquisition; this service owns the retained record state and serves it over
HTTPS. The API is read-only and requires HTTP Basic authentication with
username `arabica` and the configured reader password.

Clients are the Go `recordindex.Client` in this repository. The responses below
are the compatibility contract; server deployments may raise limits but must
stay within them.

## Conventions

- All endpoints are `GET` and return `application/json`.
- Records use the same shape as the Tab event contract: DID, collection, rkey,
  CID, revision, action, and the record value for creates and updates.
- Page sizes are at most 200 entries; a page may contain fewer entries than the
  limit when the 8 MiB response budget is reached. Continuation cursors, not
  entry counts, decide whether more data exists.
- Cursors are opaque, authenticated tokens bound to the serving database.
- Error responses use plain-text bodies with stable statuses:
  401 unauthorized, 400 invalid cursor, 410 cursor expired, 405 method not
  allowed.

## Endpoints

### `GET /health`

Returns `{"status":"ok"}`. Requires authentication. Reports that the HTTP
server and database respond; it does not report that upstream backfill has
completed.

### `GET /v1/stats`

Returns an index contents summary:

```json
{
  "records": 1234,
  "tombstones": 5,
  "changes_retained": 12000,
  "oldest_retained": 400,
  "head": 12400,
  "floor": 400,
  "collections": {"social.arabica.alpha.brew": 900}
}
```

`head - floor` is the retained change window; a cursor below `floor` receives
410. `records` counts current non-deleted records; `tombstones` are delete
markers that keep the revision guard working for stale events.

### `GET /v1/snapshot?next=&limit=`

Returns a consistent page of current records as of a fixed position, excluding
deletes. `SnapshotPage`:

```json
{
  "records": [
    {
      "did": "did:plc:...",
      "collection": "social.arabica.alpha.brew",
      "rkey": "3k...",
      "cid": "bafy...",
      "rev": "3k...",
      "action": "create",
      "live": false,
      "record": {}
    }
  ],
  "cursor": "changes-cursor-at-snapshot-position",
  "next": "opaque-continuation-or-absent"
}
```

The first request omits `next`. The snapshot position is fixed while pages are
fetched; concurrent creates and deletes do not alter earlier pages. `cursor`
can be handed to `/v1/changes` once the snapshot completes. A `next` value that
the retention window has pruned returns 410; the client restarts the snapshot.

### `GET /v1/changes?cursor=&limit=`

Returns subsequent changes in order. `ChangesPage`:

```json
{
  "changes": [
    {"position": 123, "record": {}}
  ],
  "cursor": "next-opaque-cursor",
  "has_more": true
}
```

`cursor` is always safe to persist and reuse, including for empty pages. A
cursor pruned from history returns 410; the client must re-snapshot. Repeated
or stale changes are idempotent: applying the same revision again changes
nothing.

### Invalid projection records

The shared store validates record envelopes and JSON object/type identity, not
all application-specific fields. An Arabica importer isolates a supported record
whose social projection fields have invalid types or a missing/invalid subject.
It atomically removes that URI's previous record, social rows, and notifications,
records the latest rejected revision in its local `remote_quarantine` table, and
advances the page cursor alongside other valid records. Local-write fences and
revision guards run first, so a rejected source version cannot erase protected
local or newer state. Non-social fields irrelevant to projection are not decoded;
invalid `createdAt` values use the normal import-time fallback.

A warning logs the URI, revision, and a fixed reason, never the record body.
Operators can inspect the instance database with
`SELECT source, uri, rev, reason, quarantined_at FROM remote_quarantine;`. There is at most one entry per
source/URI, not one per historical version. A newer valid revision, delete, or
snapshot reconciliation of an absent record clears it. Repeating a quarantined
revision is a no-op, including after restart. Database/storage failures and
invalid envelopes still fail and roll back the whole page; they are not
quarantined. Upstream records are never modified by this isolation.

## Retention and recovery

The service retains a bounded number of recent changes (default 100000). A
consumer that falls behind that window receives 410 and re-snapshots; no data
is lost because the snapshot covers current state.

The retained database is the only way to rebuild a lost mirror: Tab
acknowledges events after delivery, and `/resync-all` emits only differences,
so a lost record-index database must be restored from backup or re-created
against a fresh Tab acquisition state. Back up the index database consistently
(stop the service first), separately from Tab state and from any Arabica
instance's operational database.

## Collection allowlist

The database binds to the collection allowlist chosen at creation. Restarting
with a different allowlist is a startup error; changing supported collections
means creating a new index database and re-snapshotting consumers.
