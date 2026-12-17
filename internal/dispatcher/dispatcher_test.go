package dispatcher

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Webhook-engine/internal/stores"
	"Webhook-engine/internal/webhooks"
)

const secret = "whsec_test"

// fixture wires a Memory store, a dispatcher with a controllable clock, and an
// endpoint pointing at the given handler.
type fixture struct {
	store *stores.Memory
	disp  *Dispatcher
	now   time.Time
	ep    webhooks.Endpoint
}

func newFixture(t *testing.T, handler http.HandlerFunc, maxAttempts int) *fixture {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	f := &fixture{
		store: stores.NewMemory(),
		now:   time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	f.disp = New(f.store, logger, Config{RequestTimeout: 2 * time.Second})
	f.disp.Now = func() time.Time { return f.now }

	f.ep = webhooks.Endpoint{
		ID: "ep_1", URL: srv.URL, Secret: secret, Active: true,
		MaxAttempts: maxAttempts, CreatedAt: f.now,
	}
	if err := f.store.CreateEndpoint(context.Background(), f.ep); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) publish(t *testing.T) webhooks.Delivery {
	t.Helper()
	event := webhooks.Event{ID: "evt_1", Type: "invoice.paid", Payload: json.RawMessage(`{"amount":42}`), CreatedAt: f.now}
	d := webhooks.NewDelivery("dlv_1", event, f.ep, f.now)
	if err := f.store.CreateEvent(context.Background(), event, []webhooks.Delivery{d}); err != nil {
		t.Fatal(err)
	}
	return d
}

func (f *fixture) delivery(t *testing.T) webhooks.Delivery {
	t.Helper()
	d, err := f.store.GetDelivery(context.Background(), "dlv_1")
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeliverySucceedsWithValidSignature(t *testing.T) {
	var (
		mu      sync.Mutex
		gotBody []byte
		gotHdr  http.Header
	)
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody, gotHdr = body, r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}, 3)
	f.publish(t)

	if n := f.disp.Tick(context.Background()); n != 1 {
		t.Fatalf("want 1 delivery attempted, got %d", n)
	}

	d := f.delivery(t)
	if d.Status != webhooks.StatusSucceeded || d.Attempt != 1 || d.LastStatusCode != 204 {
		t.Fatalf("unexpected delivery: %+v", d)
	}

	mu.Lock()
	defer mu.Unlock()
	if err := webhooks.Verify(secret, gotHdr.Get(webhooks.SignatureHeader), gotBody, time.Minute, f.now); err != nil {
		t.Fatalf("receiver could not verify signature: %v", err)
	}
	var event webhooks.Event
	if err := json.Unmarshal(gotBody, &event); err != nil || event.ID != "evt_1" || event.Type != "invoice.paid" {
		t.Fatalf("unexpected body %s (%v)", gotBody, err)
	}
	for hdr, want := range map[string]string{
		HeaderEventID: "evt_1", HeaderEventType: "invoice.paid", HeaderDeliveryID: "dlv_1",
		HeaderAttempt: "1", "Content-Type": "application/json",
	} {
		if got := gotHdr.Get(hdr); got != want {
			t.Errorf("header %s: want %q, got %q", hdr, want, got)
		}
	}
}

func TestFailedAttemptIsRetriedWithBackoff(t *testing.T) {
	var calls atomic.Int32
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}, 3)
	f.publish(t)

	f.disp.Tick(context.Background())
	d := f.delivery(t)
	if d.Status != webhooks.StatusPending || d.Attempt != 1 || d.LastStatusCode != 500 || d.LastError == "" {
		t.Fatalf("want retry scheduled after 500, got %+v", d)
	}
	if want := f.now.Add(webhooks.BackoffDelay(1)); !d.NextAttemptAt.Equal(want) {
		t.Fatalf("next attempt: want %v got %v", want, d.NextAttemptAt)
	}

	// Not due yet: nothing happens.
	if n := f.disp.Tick(context.Background()); n != 0 {
		t.Fatalf("delivery retried before its backoff elapsed")
	}

	f.now = f.now.Add(webhooks.BackoffDelay(1))
	f.disp.Tick(context.Background())
	d = f.delivery(t)
	if d.Status != webhooks.StatusSucceeded || d.Attempt != 2 || d.LastError != "" {
		t.Fatalf("want success on second attempt, got %+v", d)
	}
}

func TestDeliveryFailsPermanentlyAfterMaxAttempts(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}, 2)
	f.publish(t)

	f.disp.Tick(context.Background())
	f.now = f.now.Add(time.Hour)
	f.disp.Tick(context.Background())

	d := f.delivery(t)
	if d.Status != webhooks.StatusFailed || d.Attempt != 2 || d.CompletedAt == nil {
		t.Fatalf("want permanent failure after 2 attempts, got %+v", d)
	}

	f.now = f.now.Add(24 * time.Hour)
	if n := f.disp.Tick(context.Background()); n != 0 {
		t.Fatal("a failed delivery must never be attempted again")
	}
}

func TestUnreachableEndpointCountsAsFailedAttempt(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {}, 3)
	f.ep.URL = "http://127.0.0.1:1" // nothing listens here
	_ = f.store.UpdateEndpoint(context.Background(), f.ep)
	f.publish(t)

	f.disp.Tick(context.Background())
	d := f.delivery(t)
	if d.Status != webhooks.StatusPending || d.Attempt != 1 || d.LastStatusCode != 0 || d.LastError == "" {
		t.Fatalf("want retry with network error recorded, got %+v", d)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example", http.StatusFound)
	}, 3)
	f.publish(t)

	f.disp.Tick(context.Background())
	if d := f.delivery(t); d.Status != webhooks.StatusPending || d.LastStatusCode != http.StatusFound {
		t.Fatalf("want 302 recorded as a failure, got %+v", d)
	}
}

func TestInactiveEndpointAbandonsDelivery(t *testing.T) {
	var calls atomic.Int32
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, 3)
	f.publish(t)

	f.ep.Active = false
	_ = f.store.UpdateEndpoint(context.Background(), f.ep)

	f.disp.Tick(context.Background())
	d := f.delivery(t)
	if d.Status != webhooks.StatusFailed || d.LastError != ErrEndpointInactive.Error() {
		t.Fatalf("want abandoned delivery, got %+v", d)
	}
	if calls.Load() != 0 {
		t.Fatal("an inactive endpoint must not be called")
	}
}

func TestStaleInFlightDeliveryIsRecovered(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {}, 3)
	f.publish(t)

	// Simulate a worker that claimed the delivery and then crashed.
	if _, err := f.store.ClaimDueDeliveries(context.Background(), f.now, 10); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)

	if n := f.disp.Tick(context.Background()); n != 1 {
		t.Fatalf("want the stale delivery to be retried, got %d attempts", n)
	}
	if d := f.delivery(t); d.Status != webhooks.StatusSucceeded {
		t.Fatalf("want success after recovery, got %+v", d)
	}
}

func TestRunStopsOnContextCancel(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {}, 3)
	f.disp.cfg.PollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.disp.Run(ctx); close(done) }()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}
