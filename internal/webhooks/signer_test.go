package webhooks

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"id":"evt_1"}`)
	header := Sign("whsec_test", now, body)

	if !strings.HasPrefix(header, "t=1767268800,v1=") {
		t.Fatalf("unexpected header format: %s", header)
	}
	if err := Verify("whsec_test", header, body, time.Minute, now); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
}

func TestVerifyRejects(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"id":"evt_1"}`)
	good := Sign("whsec_test", now, body)

	tests := []struct {
		name   string
		secret string
		header string
		body   []byte
		now    time.Time
	}{
		{"wrong secret", "whsec_other", good, body, now},
		{"tampered body", "whsec_test", good, []byte(`{"id":"evt_2"}`), now},
		{"too old", "whsec_test", good, body, now.Add(10 * time.Minute)},
		{"missing timestamp", "whsec_test", "v1=abc", body, now},
		{"missing signature", "whsec_test", "t=1767268800", body, now},
		{"garbage", "whsec_test", "nonsense", body, now},
		{"bad timestamp", "whsec_test", "t=abc,v1=abc", body, now},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Verify(tt.secret, tt.header, tt.body, 5*time.Minute, tt.now)
			if !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("want ErrInvalidSignature, got %v", err)
			}
		})
	}
}

func TestVerifyAcceptsAnyOfSeveralSignatures(t *testing.T) {
	now := time.Now()
	body := []byte(`{}`)
	header := Sign("whsec_new", now, body)
	// Simulate secret rotation: an extra, unrelated v1 value is present.
	header = strings.Replace(header, ",v1=", ",v1=deadbeef,v1=", 1)

	if err := Verify("whsec_new", header, body, time.Minute, now); err != nil {
		t.Fatalf("want success with multiple signatures, got %v", err)
	}
}

func TestDeliveryRequeue(t *testing.T) {
	now := time.Now()
	d := NewDelivery("dlv_1", Event{ID: "evt_1"}, Endpoint{ID: "ep_1", MaxAttempts: 1}, now)

	if err := d.Requeue(now); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("pending delivery must not be requeued, got %v", err)
	}

	d.MarkFailed(500, errors.New("boom"), now)
	if d.Status != StatusFailed {
		t.Fatalf("want failed, got %s", d.Status)
	}

	later := now.Add(time.Hour)
	if err := d.Requeue(later); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusPending || d.Attempt != 0 || d.CompletedAt != nil || !d.IsDue(later) {
		t.Fatalf("unexpected delivery after requeue: %+v", d)
	}
}

func TestDeliveryMarkAbandoned(t *testing.T) {
	now := time.Now()
	d := NewDelivery("dlv_1", Event{ID: "evt_1"}, Endpoint{ID: "ep_1"}, now)
	d.MarkAbandoned(errors.New("endpoint is inactive"), now)

	if d.Status != StatusFailed || d.Attempt != 0 || d.CompletedAt == nil {
		t.Fatalf("unexpected delivery after abandon: %+v", d)
	}
}
