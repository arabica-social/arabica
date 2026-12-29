# Runtime and Data Flow

Authoritative sources:

- [`internal/atproto/store_generic.go`](../../internal/atproto/store_generic.go)
- [`internal/atproto/cache.go`](../../internal/atproto/cache.go)
- [`internal/atproto/witness.go`](../../internal/atproto/witness.go)
- [`internal/firehose/index.go`](../../internal/firehose/index.go)
- [`internal/firehose/explore_index.go`](../../internal/firehose/explore_index.go)

Related decisions: [ADR-001](../adr/ADR-001-pds-records-are-authoritative.md),
[ADR-002](../adr/ADR-002-layered-local-reads-with-dirty-bypass.md), and
[ADR-003](../adr/ADR-003-local-indexes-are-rebuildable-projections.md).

## Data Authority

| Data                         | Role                                                                | Durability                                                    | Owner/source                                                                                        |
| ---------------------------- | ------------------------------------------------------------------- | ------------------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| Arabica records              | Authoritative user data                                             | PDS repository durability                                     | User's PDS                                                                                          |
| OAuth sessions and requests  | Local operational state                                             | SQLite-backed and deployment-local                            | OAuth/session storage                                                                               |
| AI access grants             | Authoritative local operational state                               | SQLite-backed, deployment-local; not reconstructible from PDS | `internal/arabica/ai` (`AccessStore`), `ai_access_grants` in the shared operational/index DB        |
| AI daily usage               | Authoritative local operational state                               | SQLite-backed, deployment-local; reset by UTC day             | `internal/arabica/ai` (`DailyUsageStore`), `ai_daily_chat_usage` in the shared operational/index DB |
| AI request log               | Local operational usage history, not authoritative provider billing | SQLite-backed, deployment-local; retained indefinitely        | `internal/arabica/ai` (`RequestLogStore`), `ai_request_log` in the shared operational/index DB      |
| Session cache                | Typed collection read optimization                                  | In-memory, two-minute validity                                | User-scoped session cache                                                                           |
| Witness records              | Local evidence of repository records                                | SQLite, recoverable through backfill/firehose                 | Firehose index                                                                                      |
| Feed/social views            | Local query projection                                              | SQLite, rebuildable from indexed records/events               | Firehose index                                                                                      |
| Explore documents and values | Search/facet projection                                             | SQLite, versioned and rebuildable                             | Explore index                                                                                       |

Local indexes can improve latency and availability but do not transfer record
ownership away from the PDS.

## AI Transport Telemetry

`internal/ai` reports content-free observations per upstream call through an
optional synchronous observer. `internal/arabica/ai.FromEnv` wires that observer
to `internal/metrics`, which owns Prometheus registration. The generic transport
does not depend on application metrics. Provider-reported tokens, failures and
latency are operational telemetry, not quota state or authoritative billing
data. Prometheus owns aggregate metric retention. Server bootstrap also attaches
an app-owned request log in the shared SQLite database. `Service.Chat` binds its
validated caller DID and client request ID to a request-scoped transport
observer; the generic transport still has no account or database dependencies.
Each completed observation appends one row, including failed/canceled calls and
calls from quota-exempt accounts. Token counts are nullable when unreported.
Writes use a separate two-second context after client cancellation; failure is
observable but does not replace a valid response. There is no automatic pruning,
PDS write, prompt logging, or per-DID Prometheus label. See
[monitoring](../monitoring.md) for schema, failure limits and alert deployment.

`internal/ai` also owns a CLIENT `chat <configured model>` span around each
provider call and wraps its HTTP transport with `otelhttp` for a nested outbound
HTTP span and trace-context propagation. AI spans carry configured model/provider
identity, the requested output-token limit, finish reasons, bounded failure
categories, and valid provider-reported token counts with an explicit usage state.
The service observer copies AI request, model, token-limit, status, finish-reason,
and usage attributes to the inbound server span without adding account
dependencies to the transport. HTTP success and AI success are
separate: an HTTP 200 truncated completion can fail the AI span. Telemetry excludes
prompts, replies, headers, and credentials; HTTP span URL attributes expose the
configured provider endpoint. No pricing rates or estimated costs are available.

## Read Paths

There is no single function that always performs three identical steps. The
layers depend on the shape of the read:

- Typed collection reads first use a valid session-cache entry.
- Eligible collection and single-record misses can use witness records from the
  firehose-backed SQLite index.
- Missing, unavailable, or deliberately bypassed witness data falls back to an
  authoritative PDS read.
- Cross-user public record reads may use the witness index or a public PDS
  client according to the owning loader and visibility rules.

### Dirty Collections

A successful local write invalidates session state and marks the affected
collection dirty. While dirty, witness collection results are not trusted
because firehose delivery can lag the completed PDS mutation. An authoritative
collection refresh repopulates session state and clears the dirty marker.

The dirty marker is a consistency guard, not a durable queue or proof that a
firehose event has arrived.

## Write Path

1. Validate and encode the requested record.
2. Create, update, or delete the record on the authenticated user's PDS.
3. After PDS success, update or remove the corresponding witness record when a
   witness implementation is available.
4. Invalidate session state and mark the collection dirty.
5. Let the firehose event authoritatively refresh indexed CID/event state.

Local cache failure after a successful PDS write can reduce freshness or
performance, but it must not redefine whether the record exists.

## Firehose, Backfill, and Derived Views

The Jetstream consumer applies repository commits to `FeedIndex`. Backfill can
also enumerate existing repository records into the same index. Feed, social,
notification, witness, and Explore capabilities share this SQLite-backed runtime
while retaining separate query responsibilities.

The main record consumer speaks Jetstream v2 (`network.bsky.jetstream.subscribeEvents`
via the `github.com/bluesky-social/jetstream` client): it live-tails the app's
collections across the public hosts with failover, resumes from a persisted
unix-microsecond witnessed-time cursor, and folds the at-least-once re-delivery
overlap idempotently. Identity and account markers arrive unfiltered by the
collection subscription and keep the connection health signal fresh. A cursor
older than the server's retention window is clamped with a warning; per-DID PDS
backfill remains the repair path for a missed range. The profile watcher
connection still speaks Jetstream v1 (`/subscribe`), whose runtime
`options_update` frames it depends on for its DID-filter changes.

When `ARABICA_JETSTREAM_API_KEY` (or `..._API_KEY_FILE`) is configured, startup
first sweeps the sealed archive from the last archived sequence position — a
full sweep on a fresh index — using the authenticated `planSnapshot`/segment
downloads. The sweep requests only commits in the app's collections. Unlike
live subscriptions, it doesn't need network-wide account, identity or sync
markers to maintain connection health. Sequence positions are meaningful only on
the primary host's namespace, so the archived position advances only during
sweeps, never from the failover-capable live tail. Replayed history folds
idempotently and never creates notifications, matching PDS backfill; the
active, unsealed segment is covered by the live tail's time-cursor resume.

Each successful batch saves its sequence and maximum witnessed time together.
Only a completed sweep advances the live cursor and starts the public live
tail, which is never sent the key. A failed download, projection or checkpoint
write stops the sweep. The consumer retries from the last saved sequence with
exponential backoff (one second to one minute, longer if the server specifies
a later rate-limit reset). A rejected key blocks the live tail until corrected.

Ordering is guarded by a durable per-URI `jetstream_record_state` row
(latest applied revision, witnessed time, and a local-write fence), written in
the same transaction as the record projection. A replayed event never applies
an older or equal revision, never touches a URI fenced by a local write-through
entry, and archive events witnessed at or before the pre-replay saved live
cursor are skipped wholesale, so replay can neither resurrect deleted records
nor overwrite newer live state. A validation failure on one record (for
example a like without a usable subject) indexes the record body without its
social projection instead of failing the stream. Storage failures still stop
replay without advancing the archived position, and the whole sweep is
resumable from it. On a database created before this table existed,
already-projected URIs carry no revision metadata, so replay skips their
archive events; combined with the cursor barrier, a historical record that was
never projected but was first published before the saved live cursor is not
recovered by replay — per-DID PDS backfill remains the repair path.

### Identity Reconciliation

Jetstream identity events are untrusted refresh hints for known or registered
DIDs. The profile watcher changes handle ownership only when the trusted AppView
profile and a fresh handle resolution agree. Failed verification preserves
existing profiles and handle mappings.

A single background worker retains at most 64 pending DID/event-kind pairs.
Changed identity hints replace older pending identity hints; account hints are
retained separately. Identical hints do not reset the retry budget. Identity
verification failures retry after 1, 5, 30, and 120 seconds without blocking
other ready work. Completed or exhausted identical hints have a 30-second
cooldown. Cancellation stops pending retries. Queue overflow drops new hints;
retry exhaustion logs a warning and retains existing data. This is bounded,
best-effort reconciliation, not a durable delivery guarantee: a later event or
explicit profile refresh may still be needed after prolonged authority lag,
overflow, or process restart.

Explore has its own schema version and rebuild operation. A rebuild clears
derived Explore rows and re-extracts searchable documents from indexed records.
The UI can continue serving results while explicitly reporting that the index is
catching up or may be stale.

## Container Packaging

The portable `deploy/Dockerfile` and the Nix `container` output package the same
Go/SPA application. Containers run as uid/gid 10001 and keep persistent SQLite
state in `/var/lib/arabica`. Packaging does not split background workers from
HTTP serving or make the runtime multi-replica. Each independent deployment
needs its own data volume and OAuth origin. See
[container operations](../containers.md).

### Optional Tab deployment scaffold

When an instance is configured with a remote record-index source
(`ARABICA_RECORD_INDEX_URL`), the shared index replaces its record Jetstream
consumer and startup PDS backfill: the instance bootstraps from a snapshot,
follows changes with a durable cursor, and keeps the profile watcher on the
local Jetstream path. The instance's database stays the only owner of its
operational state, and PDS authority and dirty-collection guards are unchanged.
Historical and snapshot records never generate notifications, and a local
write-through entry is never overwritten by a stale remote revision. Invalid
social projection records are quarantined per URI in the instance database,
with a warning and durable reason; valid records and cursor progress commit
atomically without leaving the rejected record's stale social state actionable.
Storage failures still roll back the page. See
[ADR-008](../adr/ADR-008-shared-record-index.md),
[the record index API](../api/record-index.md), and
[Nix installation](../nix-install.md#optional-tab-sidecar-scaffold).

The NixOS module can additionally run `arabica-tab.service`, disabled by default,
with separate private SQLite state and a password-protected loopback API. This
is deployment scaffolding only: Arabica has no Tab event consumer and continues
using the Jetstream/PDS-backfill paths above. The HTTP service does not depend
on the sidecar. See [Nix installation](../nix-install.md#optional-tab-sidecar-scaffold)
and [remaining integration work](../plans/tab-ingestion.md).

## Current Constraints

- Never make a local projection the only copy of a user record.
- Never require a local index write to succeed before acknowledging a completed
  PDS mutation unless a new decision deliberately changes the failure contract.
- Treat witness and Explore results as potentially lagging.
- Explore rebuild and dependency-refresh scans release their selection cursor
  before indexing individual records, so nested work cannot exhaust the shared
  SQLite connection pool.
- Preserve cross-user visibility, ownership, and moderation checks when using
  locally indexed records.
- Test both cache hits and the authoritative fallback path for correctness-
  sensitive changes.

## Transient AI image context

Chat attachment preprocessing belongs to the SPA (`web/src/lib/ai/images.ts`);
`ChatWorkspace.svelte` keeps sanitized images in a bounded, per-mounted-chat
memory map, separate from the canonical draft and persistence envelope. Home
image paste uses the same preprocessor; `homeImages.ts` transfers sanitized
attachments to chat in a single-use, account-scoped memory slot expiring after
30 seconds. No images are serialized for route navigation. Only attachment
counts are part of saved message metadata. Chat/account changes, route teardown,
pagehide and external-state reconciliation release the map and invalidate
pending preprocessing. Images cannot authorize record writes.

The app-owned assistant service validates inline images and supplies typed
multimodal context to the app-agnostic `internal/ai` provider transport. There
are no attachment records, blob uploads, remote image fetches, server archives
or disk files in this flow. Provider retention is outside Arabica's control. For
request bounds and the missing-image contract, see
[AI chat API](../api/ai-chat.md).

## Optional AI access gate

`AccessStore` in `internal/arabica/ai` owns the dedicated, bounded
`ai_access_grants` table, initialized by server composition on the existing
SQLite connection. These are operational permissions, not a record projection:
preserve the table when rebuilding indexes and include it in operational
database backups. No PDS record schema changes.

The HTTP adapter in `internal/handlers/ai_access.go` combines explicit grants
with implicit `moderation.Service.IsModerator` access (including admins). It
gates the SPA chat route and chat API before content decoding/provider work,
while status returns per-caller configured availability. Missing storage or read
errors never permit an explicit user. Grants are read by primary key per gated
request, so revocation takes effect without a cache invalidation or server
restart. Moderator management is authenticated and mutations have same-origin
protection.

`DailyUsageStore` in the same package owns the `ai_daily_chat_usage` table on
the same connection: one charged-character count per account and UTC day. The
drafting service consults it immediately before each provider call and charges
the request's message characters plus a fixed rate per image; admins and an
operator-configured DID list are exempt. Rows are keyed by account and day and
purged once that day passes, so the table stays small. Missing storage or a
failed write refuses the request rather than allowing unmetered provider spend.

Access enforcement remains separate from drafting and record mutations, even
though operational storage and drafting share the AI package; removing the
temporary rollout restriction does not require changing provider, draft
reconciliation or PDS mutation behavior.
