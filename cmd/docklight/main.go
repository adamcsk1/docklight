package main

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"docklight/internal/imageupdates"

	_ "modernc.org/sqlite"
)

//go:embed templates/*.html static/app.css static/app.js static/pwa.js static/sw.js static/offline.html static/logo.ico static/icon-192.png static/icon-512.png
var webFS embed.FS

type App struct {
	cfg            Config
	db             *sql.DB
	templates      *template.Template
	loginMu        sync.Mutex
	logins         map[string]loginAttempt
	sessionMu      sync.Mutex
	sessions       map[string]uiSession
	maintenanceMu  sync.Mutex
	verificationMu sync.RWMutex
	verificationID atomic.Uint64
	verification   masterView
	lastAgents     map[string]fleetAgent
	pendingAgents  map[string]bool
	retryAgents    bool
	verifiedAt     time.Time
	coordinator    string
	masterConflict string
	imageMonitor   *imageupdates.Monitor
	imageCheckMu   sync.RWMutex
	imageCheck     imageCheckRun
	imageCheckWake chan struct{}
	fleetMu        sync.RWMutex
	fleet          []fleetHost
	retryBindings  bool
	healthWake     chan struct{}
	healthRevision atomic.Uint64
	// Only the health worker advances the retry cursor and writes acknowledgements.
	healthNext    string
	unsavedHealth map[string]healthAck
}
type loginAttempt struct {
	Count     int
	FirstSeen int64
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(cfg.DBPath), 0700); err != nil {
		log.Fatal(err)
	}
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	app := &App{cfg: cfg, db: db}
	if err = app.initDB(); err != nil {
		log.Fatal(err)
	}
	if err = os.Chmod(cfg.DBPath, 0600); err != nil {
		log.Fatal(err)
	}
	if err = app.loadTemplates(); err != nil {
		log.Fatal(err)
	}
	if err = app.initImageUpdates(); err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var workers sync.WaitGroup
	if cfg.HealthNotifications {
		app.healthWake = make(chan struct{}, 1)
		workers.Go(func() { app.healthLoop(ctx) })
	}
	workers.Go(func() { app.sessionCleanupLoop(ctx) })
	workers.Go(func() { app.maintenanceLoop(ctx) })
	workers.Go(func() { app.imageUpdateLoop(ctx) })
	workers.Go(func() { app.fleetLoop(ctx) })
	server := &http.Server{Addr: cfg.Addr, Handler: app.routes(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: time.Minute, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	log.Printf("Docklight listening on %s%s", cfg.Addr, cfg.BaseURL)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	select {
	case err = <-serveErr:
	case <-ctx.Done():
	}
	cancel()
	shutdown, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	if shutdownErr := shutdownUI(shutdown, server, &workers); shutdownErr != nil {
		// Do not run database cleanup concurrently with unfinished workers.
		log.Fatal(shutdownErr)
	}
	for _, host := range cfg.Hosts {
		host.client.CloseIdleConnections()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func shutdownUI(ctx context.Context, server *http.Server, workers *sync.WaitGroup) error {
	finished := make(chan struct{})
	go func() { workers.Wait(); close(finished) }()
	if err := server.Shutdown(ctx); err != nil {
		_ = server.Close()
		return fmt.Errorf("HTTP shutdown incomplete: %w", err)
	}
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("background worker shutdown incomplete: %w", ctx.Err())
	}
}
