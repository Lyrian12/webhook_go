package stores

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"Webhook-engine/internal/webhooks"
)

// The same contract runs against every Store implementation, so Memory (used
// by the handler and dispatcher tests) is guaranteed to behave like Postgres.

func TestMemoryStore(t *testing.T) {
	runContract(t, func(t *testing.T) Store { return NewMemory() })
}

// TestPostgresStore runs only when WEBHOOK_TEST_DSN points at a database, e.g.
//
//	WEBHOOK_TEST_DSN='postgres://admin:play22@localhost:5432/webhookdb?sslmode=disable' go test ./internal/stores/
//
// Every sub-test gets a throwaway schema that is dropped afterwards, so your
// real tables are never touched.
func TestPostgresStore(t *testing.T) {
	dsn := os.Getenv("WEBHOOK_TEST_DSN")
	if dsn == "" {
		t.Skip("WEBHOOK_TEST_DSN not set: skipping Postgres integration test")
	}

	migration, err := os.ReadFile("../../migrations/001_init.sql")
	if err != nil {
		t.Fatal(err)
	}

	runContract(t, func(t *testing.T) Store {
		schema := fmt.Sprintf("webhook_test_%d", time.Now().UnixNano())

		admin, err := sql.Open("postgres", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Close() })
		if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })

		// lib/pq forwards unknown DSN parameters as session settings.
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()

		db, err := sql.Open("postgres", u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.Exec(string(migration)); err != nil {
			t.Fatalf("apply migration: %v", err)
		}
		return NewPostgres(db)
	})
}

func runContract(t *testing.T, newStore func(t *testing.T) Store) {
	t.Run("endpoints", func(t *testing.T) { testEndpoints(t, newStore(t)) })
	t.Run("events are created atomically", func(t *testing.T) { testCreateEvent(t, newStore(t)) })
	t.Run("claim due deliveries", func(t *testing.T) { testClaim(t, newStore(t)) })
	t.Run("update and list deliveries", func(t *testing.T) { testUpdateAndList(t, newStore(t)) })
	t.Run("requeue stale", func(t *testing.T) { testRequeueStale(t, newStore(t)) })
}

// Postgres stores microseconds, so test times are truncated to match.
func testNow() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func mustEndpoint(t *testing.T, s Store, id string, now time.Time) webhooks.Endpoint {
	t.Helper()
	ep := webhooks.Endpoint{
		ID: id, URL: "https://example.com/hook", Secret: "whsec_x",
		Active: true, MaxAttempts: 3, CreatedAt: now,
	}
	if err := s.CreateEndpoint(context.Background(), ep); err != nil {
		t.Fatal(err)
	}
	ep.EventTypes = []string{}
	return ep
}

func testEndpoints(t *testing.T, s Store) {
	ctx := context.Background()
	now := testNow()

	ep := mustEndpoint(t, s, "ep_1", now)

	got, err := s.GetEndpoint(ctx, "ep_1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(ep.CreatedAt) {
		t.Fatalf("created_at: want %v got %v", ep.CreatedAt, got.CreatedAt)
	}
	got.CreatedAt = ep.CreatedAt
	if !reflect.DeepEqual(got, ep) {
		t.Fatalf("round trip mismatch:\nwant %+v\ngot  %+v", ep, got)
	}

	if err := s.CreateEndpoint(ctx, ep); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("want ErrDuplicate, got %v", err)
	}
	if _, err := s.GetEndpoint(ctx, "ep_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	ep.EventTypes = []string{"invoice.paid", "user.created"}
	ep.Active = false
	if err := s.UpdateEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetEndpoint(ctx, "ep_1")
	if got.Active || !reflect.DeepEqual(got.EventTypes, ep.EventTypes) {
		t.Fatalf("update not persisted: %+v", got)
	}

	missing := ep
	missing.ID = "ep_missing"
	if err := s.UpdateEndpoint(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	mustEndpoint(t, s, "ep_2", now.Add(time.Second))
	list, err := s.ListEndpoints(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "ep_1" || list[1].ID != "ep_2" {
		t.Fatalf("want [ep_1 ep_2] in creation order, got %+v", list)
	}
}

func testCreateEvent(t *testing.T, s Store) {
	ctx := context.Background()
	now := testNow()
	ep := mustEndpoint(t, s, "ep_1", now)

	event := webhooks.Event{ID: "evt_1", Type: "invoice.paid", Payload: json.RawMessage(`{"amount":42}`), CreatedAt: now}
	d := webhooks.NewDelivery("dlv_1", event, ep, now)
	if err := s.CreateEvent(ctx, event, []webhooks.Delivery{d}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetEvent(ctx, "evt_1")
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]int
	if err := json.Unmarshal(got.Payload, &payload); err != nil || payload["amount"] != 42 {
		t.Fatalf("payload round trip failed: %s (%v)", got.Payload, err)
	}

	if err := s.CreateEvent(ctx, event, nil); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("want ErrDuplicate for same event id, got %v", err)
	}

	// A delivery to an unknown endpoint must roll back the whole event.
	orphan := webhooks.Event{ID: "evt_2", Type: "x", Payload: json.RawMessage(`{}`), CreatedAt: now}
	bad := webhooks.NewDelivery("dlv_2", orphan, webhooks.Endpoint{ID: "ep_missing"}, now)
	if err := s.CreateEvent(ctx, orphan, []webhooks.Delivery{bad}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound for unknown endpoint, got %v", err)
	}
	if _, err := s.GetEvent(ctx, "evt_2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("event must not exist after a failed CreateEvent, got %v", err)
	}
}

func testClaim(t *testing.T, s Store) {
	ctx := context.Background()
	now := testNow()
	ep := mustEndpoint(t, s, "ep_1", now)
	ep2 := mustEndpoint(t, s, "ep_2", now)

	event := webhooks.Event{ID: "evt_1", Type: "t", Payload: json.RawMessage(`{}`), CreatedAt: now}
	due := webhooks.NewDelivery("dlv_due", event, ep, now)
	later := webhooks.NewDelivery("dlv_later", event, ep2, now)
	later.NextAttemptAt = now.Add(time.Hour)
	if err := s.CreateEvent(ctx, event, []webhooks.Delivery{due, later}); err != nil {
		t.Fatal(err)
	}

	claimed, err := s.ClaimDueDeliveries(ctx, now, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].ID != "dlv_due" || claimed[0].Status != webhooks.StatusInFlight {
		t.Fatalf("want only dlv_due claimed in_flight, got %+v", claimed)
	}

	again, err := s.ClaimDueDeliveries(ctx, now, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("a claimed delivery must not be claimed twice, got %+v", again)
	}

	future, _ := s.ClaimDueDeliveries(ctx, now.Add(2*time.Hour), 10)
	if len(future) != 1 || future[0].ID != "dlv_later" {
		t.Fatalf("want dlv_later once its time comes, got %+v", future)
	}
}

func testUpdateAndList(t *testing.T, s Store) {
	ctx := context.Background()
	now := testNow()
	ep := mustEndpoint(t, s, "ep_1", now)
	ep2 := mustEndpoint(t, s, "ep_2", now)

	event := webhooks.Event{ID: "evt_1", Type: "t", Payload: json.RawMessage(`{}`), CreatedAt: now}
	d1 := webhooks.NewDelivery("dlv_1", event, ep, now)
	d2 := webhooks.NewDelivery("dlv_2", event, ep2, now)
	if err := s.CreateEvent(ctx, event, []webhooks.Delivery{d1, d2}); err != nil {
		t.Fatal(err)
	}

	d1.MarkFailed(503, errors.New("unavailable"), now)
	d1.MarkFailed(503, errors.New("unavailable"), now)
	d1.MarkFailed(503, errors.New("unavailable"), now) // MaxAttempts is 3: now failed
	if err := s.UpdateDelivery(ctx, d1); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetDelivery(ctx, "dlv_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != webhooks.StatusFailed || got.Attempt != 3 || got.LastStatusCode != 503 ||
		got.LastError != "unavailable" || got.CompletedAt == nil || !got.CompletedAt.Equal(now) {
		t.Fatalf("update not persisted: %+v", got)
	}

	failed, _ := s.ListDeliveries(ctx, DeliveryFilter{Status: webhooks.StatusFailed})
	if len(failed) != 1 || failed[0].ID != "dlv_1" {
		t.Fatalf("status filter: got %+v", failed)
	}
	byEndpoint, _ := s.ListDeliveries(ctx, DeliveryFilter{EndpointID: "ep_2"})
	if len(byEndpoint) != 1 || byEndpoint[0].ID != "dlv_2" {
		t.Fatalf("endpoint filter: got %+v", byEndpoint)
	}
	byEvent, _ := s.ListDeliveries(ctx, DeliveryFilter{EventID: "evt_1"})
	if len(byEvent) != 2 {
		t.Fatalf("event filter: got %+v", byEvent)
	}
	limited, _ := s.ListDeliveries(ctx, DeliveryFilter{Limit: 1})
	if len(limited) != 1 {
		t.Fatalf("limit: got %d", len(limited))
	}

	if err := s.UpdateDelivery(ctx, webhooks.Delivery{ID: "dlv_missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func testRequeueStale(t *testing.T, s Store) {
	ctx := context.Background()
	now := testNow()
	ep := mustEndpoint(t, s, "ep_1", now)

	event := webhooks.Event{ID: "evt_1", Type: "t", Payload: json.RawMessage(`{}`), CreatedAt: now}
	if err := s.CreateEvent(ctx, event, []webhooks.Delivery{webhooks.NewDelivery("dlv_1", event, ep, now)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimDueDeliveries(ctx, now, 10); err != nil {
		t.Fatal(err)
	}

	// Not stale yet.
	if n, err := s.RequeueStale(ctx, now.Add(-time.Minute), now); err != nil || n != 0 {
		t.Fatalf("want 0 requeued, got %d (%v)", n, err)
	}
	// Stale: claimed before the cutoff.
	later := now.Add(10 * time.Minute)
	if n, err := s.RequeueStale(ctx, now.Add(time.Minute), later); err != nil || n != 1 {
		t.Fatalf("want 1 requeued, got %d (%v)", n, err)
	}

	got, _ := s.GetDelivery(ctx, "dlv_1")
	if got.Status != webhooks.StatusPending {
		t.Fatalf("want pending after requeue, got %s", got.Status)
	}
}
