// Package firehose provides real-time AT Protocol event consumption via Jetstream.
// It indexes records into a local SQLite database for fast feed queries.
package firehose

// Default Jetstream public endpoints. All listed hosts serve the jetstream v2
// protocol: the main consumer's v2 client normalizes each entry to its host
// (dropping the path), while the ProfileWatcher's v1-era client still dials
// the full /subscribe URL until it migrates. Third-party v1-only relays are
// excluded because the v2 client cannot fail over to them.
var DefaultJetstreamEndpoints = []string{
	"wss://jetstream.us-east.bsky.network/subscribe",
	"wss://jetstream.us-west.bsky.network/subscribe",
	"wss://jetstream1.us-east.bsky.network/subscribe",
	"wss://jetstream1.us-west.bsky.network/subscribe",
	"wss://jetstream2.us-east.bsky.network/subscribe",
	"wss://jetstream2.us-west.bsky.network/subscribe",
}

// NSIDBlueskyProfile is the AT Protocol collection for user profile records.
// Watched by ProfileWatcher (separate connection) for known users only.
const NSIDBlueskyProfile = "app.bsky.actor.profile"

// Config holds configuration for the Jetstream consumer
type Config struct {
	// Endpoints is a list of Jetstream WebSocket URLs to connect to (with fallback rotation)
	Endpoints []string

	// WantedCollections filters events to specific collection NSIDs
	WantedCollections []string

	// APIKey authenticates Jetstream archive reads (planSnapshot, getSegment,
	// getBlock). When set, startup replays the sealed archive from the last
	// archived position before the live tail starts. The live websocket is
	// public and never sends the key.
	APIKey string

	// IndexPath is the path to the SQLite feed index database
	IndexPath string

	// ProfileCacheTTL is how long to cache profile data
	ProfileCacheTTL int64 // seconds
}

// DefaultConfig returns a configuration with sensible defaults. Caller
// must populate WantedCollections (typically from domain.App.NSIDs()) — a
// nil default forces app-aware wiring at startup so the subscription tracks
// the running app's entity set.
func DefaultConfig() *Config {
	return &Config{
		Endpoints:         DefaultJetstreamEndpoints,
		WantedCollections: nil,
		IndexPath:         "",   // Will be set based on data directory
		ProfileCacheTTL:   3600, // 1 hour
	}
}
