package webhooks

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEventValidate(t *testing.T) {
	tests := []struct {
		name    string
		event   Event
		wantErr bool
	}{
		{"valid", Event{ID: "evt_1", Type: "invoice.paid", Payload: json.RawMessage(`{"a":1}`)}, false},
		{"missing id", Event{Type: "invoice.paid", Payload: json.RawMessage(`{}`)}, true},
		{"missing type", Event{ID: "evt_1", Payload: json.RawMessage(`{}`)}, true},
		{"empty payload", Event{ID: "evt_1", Type: "invoice.paid"}, true},
		{"broken payload", Event{ID: "evt_1", Type: "invoice.paid", Payload: json.RawMessage(`{`)}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.event.Validate()
			if tt.wantErr && !errors.Is(err, ErrInvalidEvent) {
				t.Fatalf("want ErrInvalidEvent, got %v", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("want no error, got %v", err)
			}
		})
	}
}

func TestEndpointSubscribes(t *testing.T) {
	all := Endpoint{Active: true}
	if !all.Subscribes("anything") {
		t.Error("empty event types should mean subscribe to everything")
	}

	picky := Endpoint{Active: true, EventTypes: []string{"invoice.paid"}}
	if !picky.Subscribes("invoice.paid") {
		t.Error("should subscribe to a listed type")
	}
	if picky.Subscribes("user.created") {
		t.Error("should not subscribe to an unlisted type")
	}

	off := Endpoint{Active: false}
	if off.Subscribes("invoice.paid") {
		t.Error("inactive endpoint should never subscribe")
	}
}

func TestDeliveryLifecycle(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	event := Event{ID: "evt_1", Type: "invoice.paid", Payload: json.RawMessage(`{}`)}
	endpoint := Endpoint{ID: "ep_1", Active: true}

	d := NewDelivery("dlv_1", event, endpoint, now)
	if d.Status != StatusPending || d.Attempt != 0 {
		t.Fatalf("unexpected initial delivery: %+v", d)
	}
	if d.MaxAttempts != DefaultMaxAttempts {
		t.Fatalf("want default max attempts, got %d", d.MaxAttempts)
	}
	if !d.IsDue(now) {
		t.Fatal("a fresh delivery should be due immediately")
	}

	d.MarkFailed(500, errors.New("boom"), now)
	if d.Status != StatusPending {
		t.Fatalf("want retry scheduled, got %s", d.Status)
	}
	if got := d.NextAttemptAt.Sub(now); got != baseRetryDelay {
		t.Fatalf("want first retry after %s, got %s", baseRetryDelay, got)
	}
	if d.IsDue(now) {
		t.Fatal("delivery should not be due before NextAttemptAt")
	}

	d.MarkSucceeded(200, now)
	if !d.Status.IsTerminal() || d.CompletedAt == nil || d.LastError != "" {
		t.Fatalf("unexpected delivery after success: %+v", d)
	}
}

func TestDeliveryExhaustsAttempts(t *testing.T) {
	now := time.Now()
	endpoint := Endpoint{ID: "ep_1", Active: true, MaxAttempts: 2}
	d := NewDelivery("dlv_1", Event{ID: "evt_1"}, endpoint, now)

	d.MarkFailed(500, errors.New("boom"), now)
	d.MarkFailed(500, errors.New("boom"), now)

	if d.Status != StatusFailed {
		t.Fatalf("want failed after max attempts, got %s", d.Status)
	}
	if d.CompletedAt == nil {
		t.Fatal("a dead delivery must be completed")
	}
}

func TestBackoffDelay(t *testing.T) {
	if got := BackoffDelay(1); got != 10*time.Second {
		t.Errorf("attempt 1: want 10s, got %s", got)
	}
	if got := BackoffDelay(3); got != 40*time.Second {
		t.Errorf("attempt 3: want 40s, got %s", got)
	}
	if got := BackoffDelay(100); got != maxRetryDelay {
		t.Errorf("attempt 100: want cap %s, got %s", maxRetryDelay, got)
	}
}

func TestEndpointSecretIsNotSerialized(t *testing.T) {
	b, err := json.Marshal(Endpoint{ID: "ep_1", Secret: "whsec_topsecret"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "whsec_topsecret") {
		t.Fatalf("secret leaked into json: %s", b)
	}
}
