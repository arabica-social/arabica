# Optional Tab ingestion

Status: shared record index implemented; direct Tab-to-Arabica ingestion is
not planned. Arabica instances consume a shared `arabica-index` service, which
is the sole Tab consumer. See [ADR-008](../adr/ADR-008-shared-record-index.md)
and [the record index API](../api/record-index.md).

## Available

`services.arabica.tab.enable` deploys a pinned, localhost-only Tab instance with
its own SQLite state. See [Nix installation](../nix-install.md#optional-tab-sidecar-scaffold).
Arabica still uses its existing Jetstream and PDS-backfill paths. The sidecar is
not a dependency of the HTTP service and is disabled by default. Enabling it
requires a runtime password file loaded through systemd credentials; loopback
binding is not sufficient authentication for upstream's permissive WebSocket
Origin policy.

## Remaining implementation

1. Add an explicit ingestion-source selection at server composition. Default to
   existing Jetstream behavior. Configuring Tab must select a real consumer, not
   run two independent record-ingestion paths against the same index. Keep the
   profile watcher/identity reconciliation separate from record ingestion.
2. Implement a bounded, reconnecting WebSocket consumer for Tab's `/channel` in
   `internal/firehose`, using the pinned event contract. Bound message sizes and
   in-flight work. Support runtime credentials without logging them; do not
   disable this scaffold's required API authentication.
3. Route creates, updates, and deletes through the existing indexing semantics,
   retaining source DID, collection, rkey, CID, revision, and `live` status.
   Validate incoming records and preserve visibility/moderation/user boundaries.
   Backfill is existing state, not a new activity notification; avoid generating
   historical notification floods. Detect stale/replayed events, and do not let
   old backfill overwrite a newer locally indexed write.
4. Acknowledge only after all required durable index changes succeed. Audit
   current index methods for swallowed errors and non-atomic derived updates:
   receiving an event is not sufficient evidence for acknowledgment. A crash
   after commit but before ACK must safely replay; index/notification side
   effects must be idempotent. Surface permanent malformed-event failures with
   an explicit operator recovery path, not silent acknowledgment or infinite
   invisible retries.
5. Treat Jetstream identity/account events as untrusted hints. Preserve trusted
   handle/account reconciliation; an incoming deletion must not directly purge
   authoritative operational data. Tab ACKs guarantee downstream delivery, not
   completeness or authenticity of its upstream Jetstream feed.
6. Test disconnect/reconnect, duplicate delivery, delete/update ordering,
   backfill/live cutover, local write races, index failures withholding ACKs,
   cancellation, and hostile identity/account hints through a fake Tab server.
   Verify feed, witness, Explore, and notification behavior together. Check
   discovery of a repository having only each individual Arabica collection.
7. Add lag/backlog/error metrics and readiness reporting. Test deployment against
   controlled repositories before enabling it in production. Document upstream
   cursor-expiry recovery and missed-event reconciliation: the pinned Jetstream
   path does not supply the same verification/gap detection as the relay path.
8. After implementation, wire the Nix option to application source selection,
   without making HTTP availability depend on Tab availability. Update current
   runtime architecture and the applicable ADR/FDR/API contracts for actual
   behavior changes. Preserve PDS authority and existing dirty-cache guards.

## Deployment constraints to retain

- Keep Tab state separate from Arabica's operational/index database. No shared
  SQL tables or cross-process direct database access.
- Use all supported exact collection NSIDs as discovery signals, not a presumed
  mandatory profile record. Coverage depends on the discovery provider. The
  pinned Jetstream handler only auto-tracks its single signal collection, not
  the multi-signal Lightrail list; the crawler is responsible for that discovery.
- Bound application queues and account for growing durable Tab pending state.
  Acknowledgments cannot progress without a consumer. Tab's in-memory outbox
  capacity is not a durable storage limit.
- One Tab queue feeds one logical application pipeline. Multiple WebSocket
  consumers share work; they do not provide independent per-app subscriptions.
- Collection-filter expansion requires explicit resync of tracked repositories.
- No persisted Arabica record schema, NSID, unit, or ownership change is needed.
