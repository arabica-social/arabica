// Package server bootstraps and runs the Arabica HTTP server.
package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	arabicaai "tangled.org/arabica.social/arabica/internal/arabica/ai"
	arabicaapp "tangled.org/arabica.social/arabica/internal/arabica/app"
	"tangled.org/arabica.social/arabica/internal/atproto"
	"tangled.org/arabica.social/arabica/internal/atproto/oauthsqlite"
	"tangled.org/arabica.social/arabica/internal/backup"
	"tangled.org/arabica.social/arabica/internal/feed"
	"tangled.org/arabica.social/arabica/internal/firehose"
	"tangled.org/arabica.social/arabica/internal/handlers"
	"tangled.org/arabica.social/arabica/internal/metrics"
	"tangled.org/arabica.social/arabica/internal/moderation"
	moderationsqlite "tangled.org/arabica.social/arabica/internal/moderation/sqlite"
	"tangled.org/arabica.social/arabica/internal/routing"
	"tangled.org/arabica.social/arabica/internal/tracing"
	"tangled.org/arabica.social/arabica/internal/web/assets"
	"tangled.org/arabica.social/arabica/internal/web/spa"
	"tangled.org/pdewey.com/atp"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
)

// Options collects the per-invocation knobs that don't live in the App
// or in environment variables.
type Options struct {
	// KnownDIDsPath is the optional file of DIDs to backfill at startup
	// (one per line, # comments allowed). Empty skips file-based backfill.
	KnownDIDsPath string

	// DefaultPort is the public HTTP port used when <APP>_PORT is unset.
	// Empty falls back to "18910".
	DefaultPort string

	// DefaultMetricsPort is the localhost metrics port used when
	// <APP>_METRICS_PORT is unset. Empty falls back to "9101".
	DefaultMetricsPort string

	AI *arabicaai.Service
}

// The OpenTelemetry provider is process-global, including in runtime tests.
var tracingOnce sync.Once

// Run constructs the full server stack for app and serves until ctx is
// cancelled or a SIGINT/SIGTERM arrives at the signal handler the
// caller wires up. Returns nil on graceful shutdown, non-nil on a
// fatal startup error or an HTTP server failure.
//
// All persistent state — the SQLite db (<app>.db) holding feed index,
// OAuth sessions, and moderation; plus the backups/ subdir — lives
// under a single per-app data directory resolved by resolveDataDir.
//
// Production deploys should always set <APP>_DATA_DIR explicitly
// (e.g. /var/lib/arabica). Relying on the XDG fallback is fragile
// under systemd, where HOME is the service user's state dir and the
// fallback resolves to e.g. /var/lib/arabica/.local/share/arabica —
// technically functional, but easy to mistake for orphaned data.
func Run(ctx context.Context, app *arabicaapp.App, opts Options) error {
	if err := validateAppName(app.Name); err != nil {
		return err
	}
	envPrefix := strings.ToUpper(app.Name)
	remoteClient, remoteSource, err := recordIndexFromEnv()
	if err != nil {
		return err
	}

	dataDir, dataDirSource, err := resolveDataDir(envPrefix, app.Name)
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", dataDir, err)
	}

	log.Info().
		Str("app", app.Name).
		Int("descriptors", len(app.Descriptors)).
		Str("data_dir", dataDir).
		Str("data_dir_source", dataDirSource).
		Msg("Constructed app config")

	tracingOnce.Do(func() {
		tp, err := tracing.Init(context.Background(), app.Name)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to initialize tracing, continuing without it")
			return
		}
		// Shutdown is intentionally not deferred here: the provider is
		// process-global and outlives any single Run invocation.
		_ = tp
		log.Info().Msg("OpenTelemetry tracing initialized")
	})

	port := lookupAppEnv(envPrefix, "PORT")
	if port == "" {
		port = opts.DefaultPort
	}

	bindAddr := lookupAppEnv(envPrefix, "BIND_ADDR")
	if bindAddr == "" {
		bindAddr = "0.0.0.0"
	}

	publicURL := lookupAppEnv(envPrefix, "PUBLIC_URL")
	if publicURL == "" {
		publicURL = os.Getenv("SERVER_PUBLIC_URL")
	}

	// All persistent files live under dataDir (per-app, see resolveDataDir).
	// The single SQLite file holds the feed index, OAuth sessions, and
	// moderation state; it's named after the app for clarity.
	dbPath := filepath.Join(dataDir, app.Name+".db")
	if err := migrateLegacyDBPath(dataDir, app.Name); err != nil {
		return fmt.Errorf("migrate legacy db path: %w", err)
	}

	// Subscribe only to collections owned by this app.
	firehoseConfig := firehose.DefaultConfig()
	firehoseConfig.IndexPath = dbPath
	firehoseConfig.WantedCollections = app.NSIDs()
	archiveKey, err := jetstreamAPIKeyFromEnv()
	if err != nil {
		return err
	}
	if archiveKey != "" {
		firehoseConfig.APIKey = archiveKey
		log.Info().Msg("Jetstream archive replay enabled")
	}
	if ttlStr := os.Getenv(envPrefix + "_PROFILE_CACHE_TTL"); ttlStr != "" {
		if ttl, err := time.ParseDuration(ttlStr); err == nil {
			firehoseConfig.ProfileCacheTTL = int64(ttl.Seconds())
		}
	}

	feedIndex, err := firehose.NewFeedIndex(
		dbPath,
		time.Duration(firehoseConfig.ProfileCacheTTL)*time.Second,
		firehose.WithFeedableDescriptors(app.Descriptors),
		firehose.WithApp(app.NSIDBase, app.Name),
	)
	if err != nil {
		return fmt.Errorf("open database at %s: %w", dbPath, err)
	}
	// Tell the index which comment collection this binary owns so it can
	// reconstruct comment AT-URIs for moderation / like-count lookups.
	feedIndex.SetCommentNSID(app.CommentNSID())
	log.Info().Str("path", dbPath).Msg("Database opened")

	sessionStore := oauthsqlite.NewOAuthStore(feedIndex.DB())

	clientID := lookupAppEnv(envPrefix, "OAUTH_CLIENT_ID")
	redirectURI := lookupAppEnv(envPrefix, "OAUTH_REDIRECT_URI")
	if clientID == "" && redirectURI == "" {
		if publicURL != "" {
			redirectURI = publicURL + "/oauth/callback"
			clientID = publicURL + "/.well-known/oauth-client-metadata.json"
			log.Info().Str("public_url", publicURL).
				Msg("Using public URL for OAuth (reverse proxy mode)")
		} else {
			redirectURI = fmt.Sprintf("http://127.0.0.1:%s/oauth/callback", port)
			clientID = "" // Empty triggers indigo localhost mode
			log.Info().Msg("Using localhost OAuth mode (for development)")
		}
	}
	// Declare the superset of scopes in client metadata so the auth server
	// accepts both the default login (base scopes) and the elevated
	// scope-upgrade flow (base + Bluesky profile scopes) when a user opts in
	// to editing their Bluesky profile from settings. The default
	// HandleLoginSubmit requests only the base subset.
	oauthApp, err := atp.NewOAuthApp(atp.OAuthConfig{
		ClientID:    clientID,
		RedirectURI: redirectURI,
		Scopes:      app.OAuthScopesWithProfile(),
		Store:       sessionStore,
		AppName:     app.Brand.DisplayName,
	})
	if err != nil {
		return fmt.Errorf("initialize OAuth: %w", err)
	}

	feedRegistry := feed.NewPersistentRegistry(feedIndex)
	feedService := feed.NewService(feedRegistry)
	log.Info().Int("registered_users", feedRegistry.Count()).Msg("Feed service initialised")

	var firehoseConsumer *firehose.Consumer
	if remoteClient != nil {
		firehoseConsumer, err = firehose.NewRemoteConsumer(firehoseConfig, feedIndex, remoteClient, remoteSource)
		if err != nil {
			return err
		}
	} else {
		firehoseConsumer, err = firehose.NewConsumer(firehoseConfig, feedIndex)
		if err != nil {
			return fmt.Errorf("create firehose consumer: %w", err)
		}
	}
	firehoseConsumer.Start(ctx)

	profileWatcher := firehose.NewProfileWatcher(firehoseConfig, feedIndex)
	profileWatcher.Start(ctx)

	feedService.SetSource(feedIndex)

	moderationStore := moderationsqlite.NewModerationStore(feedIndex.DB())
	aiAccess, err := arabicaai.NewAccessStore(feedIndex.DB())
	if err != nil {
		return fmt.Errorf("initialize AI access: %w", err)
	}
	feedService.SetModerationFilter(moderationStore)
	log.Info().Msg("Firehose consumer started")

	// Periodic gauge collector
	metrics.StartCollector(ctx, metrics.StatsSource{
		KnownDIDCount:           feedIndex.KnownDIDCount,
		RegisteredCount:         feedRegistry.Count,
		RecordCount:             feedIndex.RecordCount,
		LikeCount:               feedIndex.TotalLikeCount,
		CommentCount:            feedIndex.TotalCommentCount,
		RecordCountByCollection: feedIndex.RecordCountByCollection,
		FirehoseConnected:       firehoseConsumer.IsConnected,
		SQLiteStats:             feedIndex.DB().Stats,
	}, 60*time.Second)

	// Prune abandoned auth requests hourly and sessions inactive for >90 days
	// (refresh tokens on bsky PDS top out around there). Indigo only deletes
	// rows on explicit logout or successful callback; closed tabs / lost
	// devices leak otherwise.
	sessionStore.StartCleanup(ctx, time.Hour, 90*24*time.Hour, time.Hour)

	// Log known DIDs already in the index.
	if knownDIDsFromDB, err := feedIndex.GetKnownDIDs(context.Background()); err == nil {
		if len(knownDIDsFromDB) > 0 {
			log.Info().Int("count", len(knownDIDsFromDB)).Strs("dids", knownDIDsFromDB).
				Msg("Known DIDs from firehose index")
		} else {
			log.Info().Msg("No known DIDs in firehose index yet (will populate as events arrive)")
		}
	} else {
		log.Warn().Err(err).Msg("Failed to retrieve known DIDs from firehose index")
	}

	// Background backfill of registered + known DIDs
	if remoteClient == nil {
		go runBackfill(ctx, firehoseConsumer, feedRegistry, opts.KnownDIDsPath)
	}

	// onAuth is called by the CookieAuth middleware when a valid session is found.
	onAuth := func(did string) {
		feedRegistry.Register(did)
		profileWatcher.Watch(did)
		if remoteClient != nil {
			return
		}
		go func() {
			if err := firehoseConsumer.BackfillDID(context.Background(), did); err != nil {
				log.Warn().Err(err).Str("did", did).Msg("Failed to backfill new user")
			}
		}()
	}

	if clientID == "" {
		log.Info().Str("mode", "localhost development").Str("redirect_uri", redirectURI).
			Msg("OAuth configured")
	} else {
		log.Info().Str("mode", "public").Str("client_id", clientID).
			Str("redirect_uri", redirectURI).Msg("OAuth configured")
	}

	atprotoClient := atproto.NewClient(oauthApp)
	log.Info().Msg("ATProto client initialized")

	sessionCache := atproto.NewSessionCache()
	stopCacheCleanup := sessionCache.StartCleanupRoutine(10 * time.Minute)
	defer stopCacheCleanup()
	log.Info().Msg("Session cache initialized with background cleanup")

	secureCookies := os.Getenv("SECURE_COOKIES") == "true"

	h := handlers.NewHandler(
		oauthApp,
		atprotoClient,
		sessionCache,
		feedService,
		feedRegistry,
		handlers.Config{
			SecureCookies: secureCookies,
			PublicURL:     publicURL,
		},
	)
	h.SetFeedIndex(feedIndex)
	h.SetWitnessCache(feedIndex)
	h.SetBrand(app.Brand)
	h.SetApp(app)

	// Moderation
	moderatorsConfigPath := os.Getenv(envPrefix + "_MODERATORS_CONFIG")
	h.SetAIAccess(aiAccess)
	moderationSvc, err := moderation.NewService(moderatorsConfigPath)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to initialize moderation service, moderation disabled")
	} else {
		h.SetModeration(moderationSvc, moderationStore)
	}
	if opts.AI != nil && opts.AI.Enabled() {
		aiUsage, err := arabicaai.NewDailyUsageStore(feedIndex.DB())
		if err != nil {
			return fmt.Errorf("initialize AI usage: %w", err)
		}
		opts.AI.SetUsageStore(aiUsage, opts.AI.DailyChars(), func(did string) bool {
			return moderationSvc != nil && moderationSvc.IsAdmin(did)
		})
		requestLog, err := arabicaai.NewRequestLogStore(feedIndex.DB())
		if err != nil {
			return fmt.Errorf("initialize AI request log: %w", err)
		}
		opts.AI.SetRequestLog(requestLog)
		log.Info().Int64("daily_chars", opts.AI.DailyChars()).Msg("AI daily allowance configured")
	}

	// Periodic cleanup of expired moderation labels
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if n, err := moderationStore.CleanExpiredLabels(ctx); err != nil {
					log.Error().Err(err).Msg("Failed to clean expired labels")
				} else if n > 0 {
					log.Info().Int("count", n).Msg("Cleaned expired moderation labels")
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	// Automated backups land under the per-app data dir.
	backupDir := filepath.Join(dataDir, "backups")
	backupDest, err := backup.NewLocalDestination(backupDir)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to create backup destination, backups disabled")
	} else {
		backupSvc := backup.NewService(backup.Config{
			ScheduleHour: 11, // 11:00 UTC = 3:00 AM PST
			Retain:       2,
			Dest:         backupDest,
		})
		backupSvc.AddSource(backup.NewSQLiteSource(app.Name, feedIndex.DB()))
		backupSvc.Start(ctx)
		h.SetBackupService(backupSvc)
		log.Info().Str("dir", backupDir).Msg("Automated backups enabled")
	}

	// Static assets: the CSS bundle is embedded at build time, or re-read
	// from disk per-request when <APP>_DEV is set. The hash-based URL
	// replaces the manually-bumped ?v= query param.
	devMode := devModeEnabled(envPrefix)
	h.SetDevMode(devMode)
	cssDevDir := ""
	if devMode {
		cssDevDir = "internal/web/assets/css"
		log.Info().Msg("Dev mode enabled — assets re-read from disk on each request; dev-only signup providers visible")
	}
	cssBundle := assets.New(assets.Config{AppName: app.Name, DevDir: cssDevDir})
	cssBundle.MustBuild()
	assets.Register(cssBundle)
	manifest := assets.NewManifest(cssBundle)
	h.SetAssetManifest(manifest)

	// The shell injects request-specific metadata into the embedded SPA build.
	var spaHandler http.Handler
	sh, err := spa.NewShellHandler(manifest, app.Name, app.Brand)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to create SPA shell handler; SPA-owned page routes will not render")
	} else {
		// Resolve per-request session data (profile, unread count,
		// moderator flag) so the SvelteKit header can render the
		// authenticated state without an extra API call.
		sh.SetSessionResolver(func(ctx context.Context, did string) spa.SessionData {
			return h.ResolveSessionData(ctx, did)
		})
		// Resolve homepage and entity OG metadata so social shares include
		// their preview image without executing JavaScript.
		sh.SetOGResolver(func(r *http.Request) spa.OGData {
			return resolvePageOG(r, h, app)
		})
		// In dev mode, re-read index.html from disk on each request
		// so `vite build --watch` output appears on the next refresh
		// without a Go restart. web/build is where vite writes.
		if devMode {
			sh.SetDevDir("web/build")
		}
		spaHandler = sh
		log.Info().Msg("SvelteKit SPA shell enabled")
	}

	// In dev mode, serve SPA assets (_app/**) from the on-disk SvelteKit
	// build so `vite build --watch` output appears on the next refresh
	// without a Go restart.
	spaAssetDevDir := ""
	if devMode && spaHandler != nil {
		spaAssetDevDir = "web/build"
	}

	// Router
	handler := routing.SetupRouter(routing.Config{
		App:               app,
		Handlers:          h,
		OAuthApp:          oauthApp,
		OnAuth:            onAuth,
		Logger:            log.Logger,
		ModerationService: moderationSvc,
		FirehoseConsumer:  firehoseConsumer,
		CSSBundle:         cssBundle,
		AI:                opts.AI,
		SPAHandler:        spaHandler,
		SPAAssetDevDir:    spaAssetDevDir,
	})

	// Internal metrics server (localhost-only)
	metricsPort := lookupAppEnv(envPrefix, "METRICS_PORT")
	if metricsPort == "" {
		metricsPort = opts.DefaultMetricsPort
	}
	if metricsPort == "" {
		metricsPort = "9101"
	}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", promhttp.Handler())
	metricsServer := &http.Server{
		Addr:    "127.0.0.1:" + metricsPort,
		Handler: metricsMux,
	}
	go func() {
		log.Info().Str("address", "127.0.0.1:"+metricsPort).
			Msg("Starting metrics server (localhost only)")
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error().Err(err).Msg("Metrics server failed to start")
		}
	}()

	// Public HTTP server
	httpServer := &http.Server{
		Addr:    bindAddr + ":" + port,
		Handler: handler,
	}
	serverErr := make(chan error, 1)
	go func() {
		log.Info().
			Str("app", app.Name).
			Str("address", bindAddr+":"+port).
			Str("url", "http://localhost:"+port).
			Bool("secure_cookies", secureCookies).
			Str("database", dbPath).
			Msg("Starting HTTP server")

		err := httpServer.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	// Wait for ctx cancellation (caller wires SIGINT/SIGTERM) or fatal HTTP error.
	select {
	case <-ctx.Done():
		log.Info().Msg("Shutdown signal received")
	case err := <-serverErr:
		if err != nil {
			return fmt.Errorf("HTTP server: %w", err)
		}
	}

	// Stop firehose first so no new events land while HTTP drains.
	log.Info().Msg("Stopping firehose consumer...")
	firehoseConsumer.Stop()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := metricsServer.Shutdown(shutdownCtx); err != nil {
		log.Error().Err(err).Msg("Metrics server shutdown error")
	}
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Error().Err(err).Msg("HTTP server shutdown error")
	}

	log.Info().Msg("Server stopped")
	return nil
}

// resolveDataDir returns the per-app data directory and the source
// that determined it. Precedence:
//
//  1. <APP>_DATA_DIR — explicit override, used by production
//     (e.g. ARABICA_DATA_DIR=/var/lib/arabica). Source: "env".
//  2. $XDG_DATA_HOME/<appName> — XDG spec compliance for local dev
//     when the user has customized XDG. Source: "xdg".
//  3. ~/.local/share/<appName> — default for local dev on Linux.
//     Source: "home".
//
// Multiple apps running on the same host get isolated dirs
// regardless of which branch fires (the appName segment ensures that).
//
// The source string is returned so startup can log *why* a given path
// was chosen — invaluable when systemd's HOME setting silently shifts
// the fallback path on a production host.
func resolveDataDir(envPrefix, appName string) (string, string, error) {
	if d := os.Getenv(envPrefix + "_DATA_DIR"); d != "" {
		return d, "env:" + envPrefix + "_DATA_DIR", nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, appName), "env:XDG_DATA_HOME", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, ".local", "share", appName), "home:~/.local/share", nil
}

// migrateLegacyDBPath renames the pre-rename feed-index.sqlite{,-wal,-shm}
// trio to <appName>.db{,-wal,-shm} when the old files exist and the new
// target does not. One-shot for existing deployments; safe to leave in.
func migrateLegacyDBPath(dataDir, appName string) error {
	oldMain := filepath.Join(dataDir, "feed-index.sqlite")
	newMain := filepath.Join(dataDir, appName+".db")
	if _, err := os.Stat(newMain); err == nil {
		return nil
	}
	if _, err := os.Stat(oldMain); err != nil {
		return nil
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		from := oldMain + suffix
		to := newMain + suffix
		if _, err := os.Stat(from); err != nil {
			continue
		}
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("rename %s -> %s: %w", from, to, err)
		}
	}
	log.Info().Str("from", oldMain).Str("to", newMain).Msg("Migrated legacy db filename")
	return nil
}

// devModeEnabled reports whether <APP>_DEV is set to a truthy value.
// Dev mode unlocks:
//   - CSS+JS hot-reload (re-read assets from disk on every request)
//   - DevOnly entries in the signup PDS catalog (e.g. pds.rip)
//   - any other developer-facing affordances gated by the handler's
//     devMode flag
func devModeEnabled(envPrefix string) bool {
	v := lookupAppEnv(envPrefix, "DEV")
	switch v {
	case "", "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// lookupAppEnv returns os.Getenv("<envPrefix>_<key>") if set, falling
// back to os.Getenv(key). This lets a binary running an app keep per-app
// overrides like ARABICA_PORT distinct, while a deploy that only sets the
// shared key continues to work unchanged.
func lookupAppEnv(envPrefix, key string) string {
	if v := os.Getenv(envPrefix + "_" + key); v != "" {
		return v
	}
	return os.Getenv(key)
}

// validateAppName ensures app.Name is safe for use as an env-var prefix
// and a path component. Allowed: lowercase letters and digits, starting
// with a letter. Rejects empty, hyphens, underscores, dots, slashes —
// all of which would silently break envPrefix construction or path joins.
func validateAppName(name string) error {
	if name == "" {
		return fmt.Errorf("app.Name must not be empty")
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return fmt.Errorf("app.Name %q invalid at index %d: must match [a-z][a-z0-9]*", name, i)
		}
	}
	return nil
}

// jetstreamAPIKeyFromEnv reads the Jetstream archive API key from
// ARABICA_JETSTREAM_API_KEY, or from the file named by
// ARABICA_JETSTREAM_API_KEY_FILE for secret mounts. Empty (both unset) keeps
// the consumer on the public live tail only; an explicitly configured but
// unreadable file fails startup.
func jetstreamAPIKeyFromEnv() (string, error) {
	if key := strings.TrimSpace(os.Getenv("ARABICA_JETSTREAM_API_KEY")); key != "" {
		return key, nil
	}
	path := strings.TrimSpace(os.Getenv("ARABICA_JETSTREAM_API_KEY_FILE"))
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read ARABICA_JETSTREAM_API_KEY_FILE: %w", err)
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", fmt.Errorf("ARABICA_JETSTREAM_API_KEY_FILE %s is empty", path)
	}
	return key, nil
}

// runBackfill collects DIDs from the registry and the known-dids file,
// removes already-backfilled ones, and indexes the rest. Runs once at
// startup (after a 5s delay for the firehose to connect first).
func runBackfill(ctx context.Context, firehoseConsumer *firehose.Consumer, feedRegistry *feed.Registry, knownDIDsFile string) {
	select {
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		return
	}

	backfillCtx, backfillSpan := tracing.HandlerSpan(ctx, "backfill.startup")
	defer backfillSpan.End()

	collectCtx, collectSpan := tracing.HandlerSpan(backfillCtx, "backfill.collect_dids")
	didsToBackfill := make(map[string]struct{})

	for _, did := range feedRegistry.List() {
		didsToBackfill[did] = struct{}{}
	}

	if knownDIDsFile != "" {
		knownDIDs, err := loadKnownDIDs(knownDIDsFile)
		if err != nil {
			log.Warn().Err(err).Str("file", knownDIDsFile).Msg("Failed to load known DIDs file")
		} else {
			for _, did := range knownDIDs {
				didsToBackfill[did] = struct{}{}
			}
			log.Info().Int("count", len(knownDIDs)).Str("file", knownDIDsFile).
				Strs("dids", knownDIDs).Msg("Loaded known DIDs from file")
		}
	}
	collectSpan.SetAttributes(attribute.Int("backfill.total_dids", len(didsToBackfill)))
	collectSpan.End()

	filterCtx, filterSpan := tracing.HandlerSpan(collectCtx, "backfill.filter_backfilled")
	alreadyBackfilled, err := firehoseConsumer.BackfilledDIDs(filterCtx)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to load backfilled DIDs, will check individually")
		alreadyBackfilled = make(map[string]struct{})
	}
	for did := range alreadyBackfilled {
		delete(didsToBackfill, did)
	}
	filterSpan.SetAttributes(
		attribute.Int("backfill.already_backfilled", len(alreadyBackfilled)),
		attribute.Int("backfill.remaining", len(didsToBackfill)),
	)
	filterSpan.End()

	_, execSpan := tracing.HandlerSpan(filterCtx, "backfill.execute",
		attribute.Int("backfill.count", len(didsToBackfill)),
	)
	successCount := 0
	for did := range didsToBackfill {
		if err := firehoseConsumer.BackfillDID(backfillCtx, did); err != nil {
			log.Warn().Err(err).Str("did", did).Msg("Failed to backfill user")
		} else {
			successCount++
		}
	}
	execSpan.SetAttributes(
		attribute.Int("backfill.success", successCount),
		attribute.Int("backfill.failed", len(didsToBackfill)-successCount),
	)
	execSpan.End()

	log.Info().
		Int("skipped", len(alreadyBackfilled)).
		Int("backfilled", successCount).
		Int("failed", len(didsToBackfill)-successCount).
		Msg("Backfill complete")
}

// loadKnownDIDs reads a file containing DIDs (one per line) and returns
// them as a slice. Lines starting with # are comments; whitespace is
// trimmed; entries not starting with "did:" are skipped with a warning.
func loadKnownDIDs(filePath string) ([]string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer func() { _ = file.Close() }()

	var dids []string
	scanner := bufio.NewScanner(file)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, "did:") {
			log.Warn().Str("file", filePath).Int("line", lineNum).Str("content", line).
				Msg("Skipping invalid DID (must start with 'did:')")
			continue
		}
		dids = append(dids, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return dids, nil
}

// resolvePageOG returns image and URL metadata for the homepage and entity
// views (/{entity}/{actor}/{id}). Other pages use the shell's brand defaults.
func resolvePageOG(r *http.Request, h *handlers.Handler, app *arabicaapp.App) spa.OGData {
	if r.URL.Path == "/" {
		baseURL := strings.TrimRight(h.PublicBaseURL(r), "/")
		return spa.OGData{
			URL:      baseURL + "/",
			Image:    baseURL + "/og-image",
			ImageAlt: app.Brand.DisplayName,
		}
	}

	// Path patterns: /{entity_path}/{actor}/{id}
	// Skip non-entity paths immediately.
	segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(segments) < 3 {
		return spa.OGData{}
	}

	entityPath := segments[0]
	actor := segments[1]
	rkey := segments[2]

	// Skip /api/ and other non-page paths.
	if entityPath == "api" || entityPath == "static" || entityPath == "_app" {
		return spa.OGData{}
	}

	// Match the entity path against the app's entity routes.
	var noun string
	for _, route := range app.EntityRoutes {
		if route.Path == entityPath {
			noun = route.Noun
			break
		}
	}
	if noun == "" {
		return spa.OGData{}
	}

	// Build the share URL (relative path).
	shareURL := "/" + entityPath + "/" + actor + "/" + rkey

	// Construct absolute base URL.
	baseURL := h.PublicBaseURL(r)

	// Resolve owner handle for a readable title.
	ownerHandle := h.ResolveOwnerHandle(r.Context(), actor)

	// Build OG metadata following the same pattern as PopulateOGFields.
	og := spa.OGData{
		Type:     "article",
		URL:      baseURL + shareURL,
		Image:    baseURL + shareURL + "/og-image",
		ImageAlt: noun + " on " + app.Brand.DisplayName,
	}
	if ownerHandle != "" {
		og.Title = fmt.Sprintf("%s from %s on %s", noun, ownerHandle, app.Brand.DisplayName)
	} else {
		og.Title = fmt.Sprintf("%s on %s", noun, app.Brand.DisplayName)
	}

	return og
}
