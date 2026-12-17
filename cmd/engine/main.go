package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"

	"Webhook-engine/internal/auth"
	"Webhook-engine/internal/dispatcher"
	"Webhook-engine/internal/stores"
)

type config struct {
	addr      string
	dsn       string
	logLevel  string
	logFormat string

	auth struct {
		enabled  bool
		issuer   string
		audience string
	}

	dispatcher struct {
		enabled        bool
		pollInterval   time.Duration
		batchSize      int
		concurrency    int
		requestTimeout time.Duration
	}
}

type application struct {
	config config
	logger *slog.Logger
	db     *sql.DB
	store  stores.Store

	// verifier checks bearer tokens; nil only when started with -auth=false.
	verifier *auth.Verifier

	// clock returns the current time; tests may replace it. Use app.now().
	clock func() time.Time
}

func (app *application) now() time.Time {
	if app.clock != nil {
		return app.clock()
	}
	// Postgres keeps microseconds: truncate so API responses match stored rows.
	return time.Now().UTC().Truncate(time.Microsecond)
}

func main() {
	if err := run(); err != nil {
		slog.Error("application terminated with error", "error", err)
		os.Exit(1)
	}
}

func run() error {
	var cfg config

	flag.StringVar(&cfg.addr, "addr", ":4000", "port default listening server")
	flag.StringVar(&cfg.dsn, "dsn", "postgres://admin:play22@localhost:5432/webhookdb?sslmode=disable", "postgres database connection")
	flag.StringVar(&cfg.logLevel, "log-level", "info", "minimum log level(WARN,INFO,ERROR,DEBUG)")
	flag.StringVar(&cfg.logFormat, "log-format", "text", "log format(text,json)")
	flag.BoolVar(&cfg.dispatcher.enabled, "dispatcher", true, "run the delivery dispatcher in this process")
	flag.DurationVar(&cfg.dispatcher.pollInterval, "poll-interval", time.Second, "how often the dispatcher looks for due deliveries")
	flag.IntVar(&cfg.dispatcher.batchSize, "batch-size", 50, "deliveries claimed per poll")
	flag.IntVar(&cfg.dispatcher.concurrency, "workers", 10, "maximum parallel outgoing webhook requests")
	flag.DurationVar(&cfg.dispatcher.requestTimeout, "request-timeout", 10*time.Second, "timeout of one delivery attempt")
	flag.BoolVar(&cfg.auth.enabled, "auth", true, "require a bearer JWT on the management API (secret in $"+jwtSecretEnv+")")
	flag.StringVar(&cfg.auth.issuer, "jwt-issuer", auth.DefaultIssuer, "required iss claim of API tokens")
	flag.StringVar(&cfg.auth.audience, "jwt-audience", auth.DefaultAudience, "required aud claim of API tokens")
	flag.Parse()

	logger, err := newLogger(cfg.logLevel, cfg.logFormat)
	if err != nil {
		return err
	}
	slog.SetDefault(logger)

	if cfg.dsn == "" {
		return errors.New("database dsn is required : pass -dsn flag or set the database url")
	}

	// Build the verifier before touching the database, so a missing secret
	// fails fast.
	verifier, err := newVerifier(cfg)
	if err != nil {
		return err
	}
	if verifier == nil {
		logger.Warn("authentication is DISABLED (-auth=false): anyone who can reach the API can use it")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := openDB(ctx, cfg.dsn)
	if err != nil {
		return fmt.Errorf("failed to connect to postgres: %w", err)
	}
	defer db.Close()

	logger.Info("database connection pool established")

	app := &application{
		config: cfg,
		logger: logger,
		db:     db,
		store:  stores.NewPostgres(db),

		verifier: verifier,
	}

	var wg sync.WaitGroup
	if cfg.dispatcher.enabled {
		d := dispatcher.New(app.store, logger.With("component", "dispatcher"), dispatcher.Config{
			PollInterval:   cfg.dispatcher.pollInterval,
			BatchSize:      cfg.dispatcher.batchSize,
			Concurrency:    cfg.dispatcher.concurrency,
			RequestTimeout: cfg.dispatcher.requestTimeout,
		})
		wg.Go(func() { d.Run(ctx) })
	}

	srv := &http.Server{
		Addr:         cfg.addr,
		Handler:      app.routes(),
		IdleTimeout:  time.Minute,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("starting http server", "addr", cfg.addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		stop()
		wg.Wait()
		return fmt.Errorf("server error: %w", err)
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining server")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shutdownErr := srv.Shutdown(shutdownCtx)

	// stop() cancels ctx in case the server failed on its own; then wait for
	// the dispatcher to finish the attempts it already started.
	stop()
	wg.Wait()

	if shutdownErr != nil {
		return fmt.Errorf("failed to shutdown server gracefully: %w", shutdownErr)
	}

	logger.Info("server stopped cleanly")
	return nil
}

// jwtSecretEnv names the environment variable holding the HMAC key that
// signs API tokens. It is not a flag because flags show up in `ps` output.
const jwtSecretEnv = "WEBHOOK_JWT_SECRET"

func newVerifier(cfg config) (*auth.Verifier, error) {
	if !cfg.auth.enabled {
		return nil, nil
	}
	secret := os.Getenv(jwtSecretEnv)
	if secret == "" {
		return nil, fmt.Errorf("authentication is enabled but $%s is not set: set it to a random string of at least %d bytes (e.g. `openssl rand -hex 32`), or run with -auth=false for local development", jwtSecretEnv, auth.MinSecretLength)
	}
	return auth.NewVerifier(auth.Config{
		Secret:   []byte(secret),
		Issuer:   cfg.auth.issuer,
		Audience: cfg.auth.audience,
	}, nil)
}

func newLogger(levelStr, formatStr string) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(levelStr)); err != nil {
		return nil, fmt.Errorf("invalid log level %q: %w", levelStr, err)
	}

	opts := &slog.HandlerOptions{
		Level:     level,
		AddSource: level == slog.LevelDebug,
	}

	var handler slog.Handler
	switch formatStr {
	case "json":
		handler = slog.NewJSONHandler(os.Stdout, opts)
	case "text":
		handler = slog.NewTextHandler(os.Stdout, opts)
	default:
		return nil, fmt.Errorf("invalid log format: %q must be 'text' or 'json'", formatStr)
	}

	return slog.New(handler), nil
}

func openDB(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}

	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(25)
	db.SetConnMaxIdleTime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, err
	}

	return db, nil
}
