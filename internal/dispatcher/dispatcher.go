// Package dispatcher delivers pending webhooks to their endpoints.
//
// One poll cycle ("tick") works like this:
//
//  1. Put back to pending any delivery stuck in_flight for longer than
//     StaleAfter (its worker crashed mid-attempt).
//  2. Atomically claim up to BatchSize due deliveries (status pending,
//     next_attempt_at <= now) and mark them in_flight.
//  3. Send each one with at most Concurrency requests in parallel: sign the
//     body, POST it, and record the outcome with Delivery.MarkSucceeded or
//     Delivery.MarkFailed, which apply the retry and backoff policy.
//
// A full batch triggers the next tick right away, so a backlog drains as fast
// as the workers allow; otherwise the dispatcher sleeps for PollInterval.
package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"Webhook-engine/internal/webhooks"
)

// Store is the subset of persistence the dispatcher needs.
type Store interface {
	ClaimDueDeliveries(ctx context.Context, now time.Time, limit int) ([]webhooks.Delivery, error)
	RequeueStale(ctx context.Context, cutoff, now time.Time) (int, error)
	GetEvent(ctx context.Context, id string) (webhooks.Event, error)
	GetEndpoint(ctx context.Context, id string) (webhooks.Endpoint, error)
	UpdateDelivery(ctx context.Context, d webhooks.Delivery) error
}

// Headers sent with every delivery, in addition to webhooks.SignatureHeader.
const (
	HeaderEventID    = "X-Webhook-Event-Id"
	HeaderEventType  = "X-Webhook-Event-Type"
	HeaderDeliveryID = "X-Webhook-Delivery-Id"
	HeaderAttempt    = "X-Webhook-Attempt"
)

// ErrEndpointInactive is recorded on deliveries abandoned because their
// endpoint was disabled after the event was published.
var ErrEndpointInactive = errors.New("endpoint is inactive")

type Config struct {
	PollInterval   time.Duration // how long to sleep when there is no backlog
	BatchSize      int           // deliveries claimed per tick
	Concurrency    int           // parallel HTTP requests
	RequestTimeout time.Duration // per-attempt HTTP timeout
	StaleAfter     time.Duration // in_flight age after which a delivery is requeued
	UserAgent      string
}

func (c Config) withDefaults() Config {
	if c.PollInterval <= 0 {
		c.PollInterval = time.Second
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 50
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 10
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 10 * time.Second
	}
	if c.StaleAfter <= c.RequestTimeout {
		c.StaleAfter = 5 * time.Minute
		if c.StaleAfter <= c.RequestTimeout {
			c.StaleAfter = 2 * c.RequestTimeout
		}
	}
	if c.UserAgent == "" {
		c.UserAgent = "Webhook-engine/1.0"
	}
	return c
}

type Dispatcher struct {
	store  Store
	logger *slog.Logger
	cfg    Config
	client *http.Client

	// Now is the clock; tests may replace it.
	Now func() time.Time
}

func New(store Store, logger *slog.Logger, cfg Config) *Dispatcher {
	cfg = cfg.withDefaults()
	return &Dispatcher{
		store:  store,
		logger: logger,
		cfg:    cfg,
		client: &http.Client{
			Timeout: cfg.RequestTimeout,
			// Never follow redirects: a 3xx is a misconfigured endpoint, and
			// following it could send signed payloads somewhere unexpected.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Now: func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) },
	}
}

// Run polls until ctx is cancelled. Attempts already in progress when ctx is
// cancelled are allowed to finish so their outcome is saved.
func (d *Dispatcher) Run(ctx context.Context) {
	d.logger.Info("dispatcher started",
		"poll_interval", d.cfg.PollInterval, "batch_size", d.cfg.BatchSize, "concurrency", d.cfg.Concurrency)

	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			d.logger.Info("dispatcher stopped")
			return
		case <-timer.C:
		}

		wait := d.cfg.PollInterval
		if n := d.Tick(ctx); n >= d.cfg.BatchSize {
			wait = 0 // backlog: go again immediately
		}
		timer.Reset(wait)
	}
}

// Tick runs a single poll cycle and returns how many deliveries it attempted.
func (d *Dispatcher) Tick(ctx context.Context) int {
	if ctx.Err() != nil {
		return 0
	}
	now := d.Now()

	if n, err := d.store.RequeueStale(ctx, now.Add(-d.cfg.StaleAfter), now); err != nil {
		d.logger.Error("failed to requeue stale deliveries", "error", err)
	} else if n > 0 {
		d.logger.Warn("requeued stale in-flight deliveries", "count", n)
	}

	batch, err := d.store.ClaimDueDeliveries(ctx, now, d.cfg.BatchSize)
	if err != nil {
		if ctx.Err() == nil {
			d.logger.Error("failed to claim due deliveries", "error", err)
		}
		return 0
	}

	// Attempts must not be cut short by shutdown, otherwise they would stay
	// in_flight until StaleAfter. Each one is still bounded by its timeout.
	workCtx := context.WithoutCancel(ctx)

	sem := make(chan struct{}, d.cfg.Concurrency)
	var wg sync.WaitGroup
	for _, delivery := range batch {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			d.process(workCtx, delivery)
		})
	}
	wg.Wait()

	return len(batch)
}

func (d *Dispatcher) process(ctx context.Context, delivery webhooks.Delivery) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.RequestTimeout+5*time.Second)
	defer cancel()

	log := d.logger.With("delivery_id", delivery.ID, "event_id", delivery.EventID, "endpoint_id", delivery.EndpointID)

	event, err := d.store.GetEvent(ctx, delivery.EventID)
	if err != nil {
		d.fail(ctx, log, &delivery, 0, fmt.Errorf("load event: %w", err))
		return
	}
	endpoint, err := d.store.GetEndpoint(ctx, delivery.EndpointID)
	if err != nil {
		d.fail(ctx, log, &delivery, 0, fmt.Errorf("load endpoint: %w", err))
		return
	}

	if !endpoint.Active {
		delivery.MarkAbandoned(ErrEndpointInactive, d.Now())
		d.save(ctx, log, delivery)
		log.Warn("delivery abandoned: endpoint inactive")
		return
	}

	start := time.Now()
	status, err := d.send(ctx, event, endpoint, delivery)
	elapsed := time.Since(start)

	if err != nil {
		d.fail(ctx, log.With("duration", elapsed), &delivery, status, err)
		return
	}

	delivery.MarkSucceeded(status, d.Now())
	d.save(ctx, log, delivery)
	log.Info("delivery succeeded", "status_code", status, "attempt", delivery.Attempt, "duration", elapsed)
}

func (d *Dispatcher) fail(ctx context.Context, log *slog.Logger, delivery *webhooks.Delivery, status int, cause error) {
	delivery.MarkFailed(status, cause, d.Now())
	d.save(ctx, log, *delivery)

	if delivery.Status == webhooks.StatusFailed {
		log.Error("delivery failed permanently",
			"status_code", status, "attempt", delivery.Attempt, "error", cause)
		return
	}
	log.Warn("delivery attempt failed, retry scheduled",
		"status_code", status, "attempt", delivery.Attempt, "next_attempt_at", delivery.NextAttemptAt, "error", cause)
}

func (d *Dispatcher) save(ctx context.Context, log *slog.Logger, delivery webhooks.Delivery) {
	if err := d.store.UpdateDelivery(ctx, delivery); err != nil {
		// The row stays in_flight and RequeueStale will pick it up again.
		log.Error("failed to save delivery outcome", "error", err)
	}
}

// send performs one HTTP attempt. It returns the response status code (0 when
// no response was received) and a non-nil error unless the endpoint answered
// with a 2xx.
func (d *Dispatcher) send(ctx context.Context, event webhooks.Event, endpoint webhooks.Endpoint, delivery webhooks.Delivery) (int, error) {
	body, err := json.Marshal(event)
	if err != nil {
		return 0, fmt.Errorf("encode event: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.URL, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", d.cfg.UserAgent)
	req.Header.Set(HeaderEventID, event.ID)
	req.Header.Set(HeaderEventType, event.Type)
	req.Header.Set(HeaderDeliveryID, delivery.ID)
	req.Header.Set(HeaderAttempt, strconv.Itoa(delivery.Attempt+1))
	req.Header.Set(webhooks.SignatureHeader, webhooks.Sign(endpoint.Secret, d.Now(), body))

	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	// Drain a bounded amount so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, fmt.Errorf("endpoint responded with status %d", resp.StatusCode)
}
