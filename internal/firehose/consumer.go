package firehose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	js "github.com/bluesky-social/jetstream"
	"github.com/jcalabro/atmos/xrpc"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"tangled.org/arabica.social/arabica/internal/metrics"
)

// JetstreamCommit represents the commit data within a Jetstream event.
type JetstreamCommit struct {
	Rev        string          `json:"rev"`
	Operation  string          `json:"operation"` // "create", "update", "delete"
	Collection string          `json:"collection"`
	RKey       string          `json:"rkey"`
	Record     json.RawMessage `json:"record,omitempty"`
	CID        string          `json:"cid"`
}

// JetstreamIdentity represents the identity payload of a Jetstream event.
// Emitted when a DID's handle or PDS endpoint changes.
type JetstreamIdentity struct {
	DID    string `json:"did"`
	Handle string `json:"handle,omitempty"`
	Seq    int64  `json:"seq"`
	Time   string `json:"time"`
}

// JetstreamAccount represents the account payload of a Jetstream event.
// Status is one of "active", "deleted", "deactivated", "suspended", "takendown".
type JetstreamAccount struct {
	Active bool   `json:"active"`
	DID    string `json:"did"`
	Seq    int64  `json:"seq"`
	Status string `json:"status,omitempty"`
	Time   string `json:"time"`
}

// JetstreamEvent represents an event from Jetstream. Retained as a package-local
// type so integration tests and ProfileWatcher can pass events through
// ProcessEvent without depending on the upstream jetstream v2 Event shape.
type JetstreamEvent struct {
	DID      string             `json:"did"`
	TimeUS   int64              `json:"time_us"`
	Kind     string             `json:"kind"` // "commit", "identity", "account"
	Commit   *JetstreamCommit   `json:"commit,omitempty"`
	Identity *JetstreamIdentity `json:"identity,omitempty"`
	Account  *JetstreamAccount  `json:"account,omitempty"`
}

// timeCursorFloor mirrors the upstream jetstream heuristic that separates a
// unix-microsecond timestamp cursor (>= 10^15) from a per-instance sequence
// cursor. Batch.LastCursor returns the witnessed timestamp under
// WithCursorMode(CursorTime); the guard keeps a sequence number from being
// persisted if that mode ever changes.
const timeCursorFloor = 1_000_000_000_000_000

// Consumer consumes events from Jetstream and indexes them. Connection
// lifecycle, host failover, decompression, and reconnection are delegated to
// the upstream jetstream v2 client; this type owns the arabica-specific
// indexing pipeline, cursor persistence, and metrics. A supervisor loop
// resubscribes from the persisted cursor if the client reports a terminal
// stream error.
type Consumer struct {
	config    *Config
	index     *FeedIndex
	wantedSet map[string]struct{} // membership lookup over config.WantedCollections
	hosts     []string

	clientMu     sync.Mutex
	client       *js.Client
	clientLogger *slog.Logger

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	stopOnce  sync.Once
	connected atomic.Bool
	cursor    atomic.Int64
	seqCursor atomic.Int64
	replaying atomic.Bool

	remote *remoteImporter
}

// NewConsumer creates a new Jetstream consumer. The subscription is validated
// eagerly so a malformed collection NSID fails startup instead of silently
// delivering nothing.
func NewConsumer(config *Config, index *FeedIndex) (*Consumer, error) {
	wantedSet := make(map[string]struct{}, len(config.WantedCollections))
	for _, coll := range config.WantedCollections {
		wantedSet[coll] = struct{}{}
	}

	c := &Consumer{
		config:       config,
		index:        index,
		wantedSet:    wantedSet,
		hosts:        config.Endpoints,
		clientLogger: slog.New(zerolog.NewSlogHandler(log.Logger.With().Str("component", "jetstream").Logger())),
	}
	if len(c.hosts) == 0 {
		c.hosts = DefaultJetstreamEndpoints
	}

	cursor, err := index.GetCursor(context.Background())
	if err != nil {
		return nil, fmt.Errorf("read stored cursor: %w", err)
	}
	if cursor > 0 {
		c.cursor.Store(cursor)
		log.Info().Int64("cursor", cursor).Msg("firehose: loaded cursor from index")
	}
	if seq, err := index.GetSeqCursor(context.Background()); err != nil {
		return nil, fmt.Errorf("read stored archive position: %w", err)
	} else if seq > 0 {
		c.seqCursor.Store(seq)
		log.Info().Int64("seq", seq).Msg("firehose: loaded archive position from index")
	}

	client, err := c.buildClient()
	if err != nil {
		return nil, err
	}
	c.client = client
	return c, nil
}

// buildClient constructs a live-tail client. The stored cursor is a
// unix-microsecond timestamp, so CursorTime mode applies: the client can
// resume on any host and fail over between hosts, re-delivering the rewind
// overlap that the indexing pipeline folds idempotently. Identity and
// account markers are intentionally not filtered out server-side: they keep
// the connection gauge fresh on an otherwise quiet collection stream and are
// ignored by handleEvent.
func (c *Consumer) buildClient() (*js.Client, error) {
	opts := []js.Option{
		js.WithCollections(c.config.WantedCollections),
		js.WithCursorMode(js.CursorTime),
		js.WithFailoverHosts(c.hosts[1:]...),
		js.WithLogger(c.clientLogger),
	}
	if cursor := c.cursor.Load(); cursor > 0 {
		opts = append(opts, js.WithLiveCursor(uint64(cursor)))
	}
	return js.Subscribe(c.hosts[0], opts...)
}

// Start begins consuming events in a background goroutine
func (c *Consumer) Start(ctx context.Context) {
	if c.remote != nil {
		c.remote.start(ctx)
		return
	}
	ctx, c.cancel = context.WithCancel(ctx)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.supervise(ctx)
	}()
}

// Stop gracefully stops the consumer
func (c *Consumer) Stop() {
	if c.remote != nil {
		c.remote.stop.Do(func() {
			if c.remote.cancel != nil {
				c.remote.cancel()
				<-c.remote.done
			}
		})
		return
	}
	c.stopOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.clientMu.Lock()
		client := c.client
		c.client = nil
		c.clientMu.Unlock()
		if client != nil {
			_ = client.Close()
		}
	})
	c.wg.Wait()
	c.connected.Store(false)
	metrics.FirehoseConnectionState.Set(0)
}

// IsConnected reports whether the consumer is connected to Jetstream.
func (c *Consumer) IsConnected() bool {
	if c.remote != nil {
		return c.remote.connected.Load()
	}
	return c.connected.Load()
}

// handleEvent bridges jetstream v2 events into the arabica indexing pipeline.
// Non-commit kinds are ignored here; the ProfileWatcher connection owns
// identity and account handling.
func (c *Consumer) handleEvent(_ context.Context, evt *js.Event) error {
	if evt == nil || evt.Kind != js.KindCommit || evt.Commit == nil {
		return nil
	}
	if !c.isWantedCollection(evt.Commit.Collection) {
		return nil
	}

	metrics.FirehoseEventsTotal.WithLabelValues(evt.Commit.Collection, metricOperation(string(evt.Commit.Operation))).Inc()

	log.Debug().
		Str("did", evt.DID).
		Str("collection", evt.Commit.Collection).
		Str("operation", string(evt.Commit.Operation)).
		Str("rkey", evt.Commit.Rkey).
		Msg("firehose: processing event")

	event, err := toPipelineEvent(evt)
	if err != nil {
		return err
	}
	return c.orderedCommit(event)
}

// toPipelineEvent converts an upstream jetstream v2 Event into the
// package-local JetstreamEvent the indexing pipeline consumes. The local
// shape stays because ProfileWatcher and the integration harness construct
// events directly.
func toPipelineEvent(evt *js.Event) (JetstreamEvent, error) {
	out := JetstreamEvent{DID: evt.DID, TimeUS: evt.TimeUS, Kind: string(evt.Kind)}
	if evt.Commit == nil {
		return out, nil
	}
	var record json.RawMessage
	if evt.Commit.Record != nil {
		data, err := json.Marshal(evt.Commit.Record)
		if err != nil {
			return out, fmt.Errorf("marshal record: %w", err)
		}
		record = data
	}
	out.Commit = &JetstreamCommit{
		Rev:        evt.Commit.Rev,
		Operation:  string(evt.Commit.Operation),
		Collection: evt.Commit.Collection,
		RKey:       evt.Commit.Rkey,
		Record:     record,
		CID:        evt.Commit.CID,
	}
	return out, nil
}

// supervise keeps a live tail running for the life of the consumer. The
// client reconnects and rotates hosts internally, but a terminal error ends
// iteration, so this loop resubscribes from the last persisted cursor with
// backoff.
func (c *Consumer) supervise(ctx context.Context) {
	if c.config.APIKey != "" {
		c.retryArchive(ctx)
	}
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for ctx.Err() == nil {
		if err := c.stream(ctx); err != nil && ctx.Err() == nil {
			c.setDisconnected()
			metrics.FirehoseErrorsTotal.Inc()
			log.Error().Err(err).Msg("firehose: jetstream stream ended; resubscribing")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (c *Consumer) retryArchive(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := c.replayArchive(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		metrics.FirehoseErrorsTotal.Inc()
		delay := backoff
		var xe *xrpc.Error
		if errors.As(err, &xe) && xe.IsRateLimited() && xe.RateLimit != nil {
			delay = max(delay, time.Until(xe.RateLimit.Reset))
		}
		log.Error().Err(err).Int64("from_seq", c.seqCursor.Load()).Dur("retry_ms", delay).Msg("firehose: archive replay failed; retrying before live tail")
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (c *Consumer) replayArchive(ctx context.Context) error {
	liveFloor := c.cursor.Load()
	witnessed, err := c.index.archiveWitnessed(ctx)
	if err != nil {
		return fmt.Errorf("read archive checkpoint: %w", err)
	}
	from := c.seqCursor.Load()
	client, err := js.Subscribe(c.hosts[0], []js.Option{
		js.WithCollections(c.config.WantedCollections),
		js.WithAPIKey(c.config.APIKey),
		js.WithAfterSeq(uint64(from)),
		js.WithSnapshotOnly(),
		js.WithKinds([]js.Kind{js.KindCommit}),
		js.WithLogger(c.clientLogger),
	}...)
	if err != nil {
		return err
	}
	defer client.Close()

	c.replaying.Store(true)
	defer c.replaying.Store(false)

	log.Info().Int64("from_seq", from).Msg("firehose: replaying sealed archive")
	started := time.Now()
	events := 0
	for batch, err := range client.Events(ctx) {
		if err != nil {
			// Continuing after a download error skips that entry in the SDK.
			return err
		}
		lastSeq, lastWitnessed := int64(0), int64(0)
		for i := range batch.Events() {
			ev := &batch.Events()[i]
			events++
			if int64(ev.Seq) > lastSeq {
				lastSeq = int64(ev.Seq)
			}
			if ev.WitnessedAtUS > lastWitnessed {
				lastWitnessed = ev.WitnessedAtUS
			}
			if liveFloor >= timeCursorFloor && ev.WitnessedAtUS <= liveFloor {
				continue
			}
			if err := c.handleEvent(ctx, ev); err != nil {
				return fmt.Errorf("project archive event %d: %w", ev.Seq, err)
			}
		}
		if lastSeq > c.seqCursor.Load() {
			if lastWitnessed >= timeCursorFloor {
				witnessed = max(witnessed, lastWitnessed)
			}
			if err := c.index.setArchiveCheckpoint(ctx, lastSeq, witnessed); err != nil {
				return fmt.Errorf("persist archive checkpoint: %w", err)
			}
			c.seqCursor.Store(lastSeq)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// An interrupted sweep can resume with another commit at the same timestamp.
	// Only a complete sweep may advance the live cursor used to skip old events.
	if witnessed > liveFloor {
		if err := c.index.SetCursor(ctx, witnessed); err != nil {
			return fmt.Errorf("persist live handoff cursor: %w", err)
		}
		c.cursor.Store(witnessed)
	}
	log.Info().
		Int("events", events).
		Int64("last_seq", c.seqCursor.Load()).
		Dur("elapsed", time.Since(started).Round(time.Millisecond)).
		Msg("firehose: archive replay complete")
	return nil
}

// stream runs one client's Events iteration to completion, returning only on
// a terminal error or context cancellation. Recoverable errors, including
// reconnect notifications after transient failures, are logged and iterated
// past.
func (c *Consumer) stream(ctx context.Context) error {
	client, err := c.buildClient()
	if err != nil {
		return err
	}

	c.clientMu.Lock()
	c.client = client
	c.clientMu.Unlock()
	defer client.Close()

	for batch, err := range client.Events(ctx) {
		if err != nil {
			if errors.Is(err, js.ErrFatal) {
				return err
			}
			c.noteStreamError(err)
			continue
		}
		c.connected.Store(true)
		metrics.FirehoseConnectionState.Set(1)
		c.index.SetReady(true)
		for i := range batch.Events() {
			if err := c.handleEvent(ctx, &batch.Events()[i]); err != nil {
				metrics.FirehoseErrorsTotal.Inc()
				return fmt.Errorf("process live event: %w", err)
			}
		}
		if cursor := batch.LastCursor(); cursor >= timeCursorFloor {
			c.persistCursor(ctx, int64(cursor))
		}
	}
	return ctx.Err()
}

func (c *Consumer) noteStreamError(err error) {
	c.setDisconnected()
	metrics.FirehoseErrorsTotal.Inc()
	if errors.Is(err, js.ErrCursorClamped) {
		log.Warn().Err(err).Msg("firehose: cursor older than server retention; events before the retention floor were missed")
		return
	}
	log.Warn().Err(err).Msg("firehose: jetstream stream error")
}

func (c *Consumer) setDisconnected() {
	c.connected.Store(false)
	metrics.FirehoseConnectionState.Set(0)
}

func (c *Consumer) persistCursor(ctx context.Context, cursor int64) {
	c.cursor.Store(cursor)
	if err := c.index.SetCursor(ctx, cursor); err != nil {
		log.Warn().Err(err).Msg("firehose: failed to persist cursor")
	}
}

// ProcessEvent processes a single Jetstream event through the indexing pipeline.
// Exported for use in integration tests where events are fed from a test PDS
// firehose rather than a live Jetstream connection.
func (c *Consumer) ProcessEvent(event JetstreamEvent) error {
	if event.Kind != "commit" || event.Commit == nil {
		return nil
	}
	if !c.isWantedCollection(event.Commit.Collection) {
		return nil
	}
	return c.orderedCommit(event)
}

// metricOperation bounds the remote operation value before it becomes a
// Prometheus label.
func metricOperation(operation string) string {
	switch operation {
	case "create", "update", "delete":
		return operation
	default:
		return "unknown"
	}
}

// isWantedCollection reports whether the collection NSID is in this
// consumer's WantedCollections set. When the set is empty (e.g. test
// fixtures that didn't configure it), everything is accepted so the
// existing behavior of those tests is preserved.
func (c *Consumer) isWantedCollection(collection string) bool {
	if len(c.wantedSet) == 0 {
		return true
	}
	_, ok := c.wantedSet[collection]
	return ok
}

// BackfillDID backfills records for a specific DID using the consumer's
// configured WantedCollections (which come from app.NSIDs() at startup).
func (c *Consumer) BackfillDID(ctx context.Context, did string) error {
	if c.remote != nil {
		return nil
	}
	return c.index.BackfillUser(ctx, did, c.config.WantedCollections)
}

// BackfilledDIDs returns the set of all DIDs that have been backfilled.
func (c *Consumer) BackfilledDIDs(ctx context.Context) (map[string]struct{}, error) {
	return c.index.BackfilledDIDs(ctx)
}
