package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	arabicaapp "tangled.org/arabica.social/arabica/internal/arabica/app"
	"tangled.org/arabica.social/arabica/internal/recordindex"
)

type config struct {
	listen      string
	database    string
	password    string
	tabURL      string
	tabPassword string
	retention   int
}

func loadConfig(lookup func(string) string) (config, error) {
	cfg := config{
		listen:    lookup("ARABICA_INDEX_LISTEN"),
		database:  lookup("ARABICA_INDEX_DB_PATH"),
		tabURL:    lookup("ARABICA_INDEX_TAB_URL"),
		retention: 100000,
	}
	if cfg.listen == "" {
		cfg.listen = "127.0.0.1:2481"
	}
	if cfg.database == "" {
		cfg.database = "index.db"
	}
	if cfg.tabURL == "" {
		cfg.tabURL = "ws://127.0.0.1:2480/channel"
	}
	if raw := lookup("ARABICA_INDEX_RETENTION_EVENTS"); raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 1 || count > 10000000 {
			return config{}, errors.New("ARABICA_INDEX_RETENTION_EVENTS must be between 1 and 10000000")
		}
		cfg.retention = count
	}
	if _, _, err := net.SplitHostPort(cfg.listen); err != nil {
		return config{}, errors.New("ARABICA_INDEX_LISTEN must be a host:port address")
	}
	var err error
	cfg.password, err = recordindex.ReadPasswordFile(lookup("ARABICA_INDEX_PASSWORD_FILE"))
	if err != nil {
		return config{}, fmt.Errorf("index reader credential: %w", err)
	}
	cfg.tabPassword, err = recordindex.ReadPasswordFile(lookup("ARABICA_INDEX_TAB_PASSWORD_FILE"))
	if err != nil {
		return config{}, fmt.Errorf("Tab credential: %w", err)
	}
	return cfg, nil
}

func run(ctx context.Context, cfg config) error {
	if err := os.MkdirAll(filepath.Dir(cfg.database), 0700); err != nil {
		return errors.New("index database directory could not be created")
	}
	store, err := recordindex.Open(cfg.database, arabicaapp.New().NSIDs(), cfg.retention)
	if err != nil {
		return fmt.Errorf("open shared record index: %w", err)
	}
	defer store.Close()
	consumer, err := recordindex.NewTabConsumer(cfg.tabURL, cfg.tabPassword, store)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return errors.New("shared record index listener could not start")
	}
	defer listener.Close()
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); consumer.Run(workerCtx) }()
	server := &http.Server{
		Handler:           store.Handler(cfg.password),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		BaseContext:       func(net.Listener) context.Context { return workerCtx },
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	slog.Info("Shared Arabica record index listening", "address", listener.Addr().String())
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-served:
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
	}
	<-workerDone
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return errors.New("shared record index HTTP server failed")
	}
	return nil
}

func tabCollections() []string {
	collections := arabicaapp.New().NSIDs()
	sort.Strings(collections)
	return collections
}

func main() {
	flag.Parse()
	if flag.NArg() > 0 && flag.Arg(0) == "tab-env" {
		for _, name := range []string{"TAB_COLLECTION_FILTERS", "TAB_LIGHT_RAIL_SIGNAL_COLLECTIONS"} {
			fmt.Printf("%s=%q\n", name, strings.Join(tabCollections(), ","))
		}
		return
	}
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		slog.Error("Invalid shared index configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		slog.Error("Shared record index stopped", "error", err)
		os.Exit(1)
	}
}
