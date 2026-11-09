# ADR-008: Shared Record Index for Multi-Instance Backfill

**Status:** Accepted
**Recorded:** 2026-11-09

## Context

Arabica instances currently acquire records independently: each runs its own
Jetstream consumer and PDS backfill into its own SQLite witness index. For
operators running several instances, that repeats discovery and backfill per
instance and makes bootstrap of a new instance slow. AT Protocol sync utilities
(Tap, and Bailey Townsend's Tab fork) handle discovery, backfill, and filtered
Jetstream delivery efficiently, but their acknowledged work-queue delivery
model removes events after acknowledgment, so they retain no queryable record
state and cannot serve several independent consumers.

## Decision Drivers

- One acquisition pipeline should feed many Arabica instances, each advancing
  independently.
- Live input must stay collection-filtered (Jetstream), not full-firehose;
  Arabica's traffic does not justify full-network ingestion cost.
- Local record indexes remain rebuildable projections (ADR-003); the PDS stays
  authoritative (ADR-001).
- Backfill data must not flood notifications or overwrite newer local writes.

## Decision

Introduce an optional standalone `arabica-index` service that consumes a Tab
channel, retains every current record revision in its own SQLite database with
a bounded ordered change log, and serves authenticated snapshot and change
pages. Arabica instances gain a remote record-index source: when configured,
they bootstrap from a snapshot, follow changes with a durable per-source
cursor, and skip their own record Jetstream consumption and startup PDS
backfill. The profile watcher and trusted identity reconciliation stay on the
existing Jetstream path. Tab remains unmodified upstream; the acknowledgment
lifecycle is an internal detail of the index service, which commits record
state before acknowledging.

## Alternatives Considered

### Fork Tab to retain records

Reuses discovery and backfill but replaces the delivery model the fork is
built around, leaving the operator maintaining most of Tap.

### Extend Hydrant with Jetstream input

Hydrant's retained-record database and replay cursors match the desired
consumer model, but its ingestion is verified relay traffic; adding unverified
Jetstream input breaks its verification assumptions. Its output-only Jetstream
endpoint does not reduce inbound bandwidth.

### Per-instance Tab consumers

Tab shards one queue across connected consumers, so independent instances
cannot share one Tab reliably; each instance would need its own Tab and its
own full discovery/backfill.

## Consequences

### Positive

- New instances bootstrap from a snapshot instead of re-crawling PDSes.
- One filtered Jetstream subscription serves every instance.
- Consumers are stateless against each other; rebuilding an instance is a
  re-snapshot.

### Negative

- Two more services (Tab, index) to operate and back up; the retained index is
  the only rebuild source after loss because Tab drops acknowledged events.
- Change-log retention bounds replay; a consumer that falls too far behind
  must re-snapshot.
- Record events acquired through Jetstream are not independently verified;
  identity/account reconciliation must stay on the trusted path.
- Collection allowlist changes require a new index database and consumer
  re-snapshot.

## Current Constraints

- The index stores only rebuildable record state. Sessions, moderation,
  settings, and notifications stay in each instance's own database.
- Acknowledge a Tab event only after its record change is durably committed.
- Identity and account events from Tab must not delete records or operational
  state.
- Remote import must never overwrite a newer local write-through cache entry,
  and historical (snapshot/backfill) records must not create notifications.
- HTTP availability must not depend on the index service being reachable.

## Related

- Architecture inventory: [runtime-and-data-flow](../architecture/runtime-and-data-flow.md)
- Plans: [tab-ingestion](../plans/tab-ingestion.md)
- API: [record-index](../api/record-index.md)
