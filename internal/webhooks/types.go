package webhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// ErrInvalidEvent and ErrInvalidEndpoint are sentinel errors: every validation
// failure wraps one of them, so a caller can ask errors.Is(err, ErrInvalidEvent)
// instead of matching on the error text.
var (
	ErrInvalidEvent    = errors.New("webhooks: invalid event")
	ErrInvalidEndpoint = errors.New("webhooks: invalid endpoint")
)

// Event is something that happened in your system and that customers may want
// to know about. It is immutable: once recorded it is never modified, only
// delivered (possibly many times, to many endpoints).
type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// Validate reports whether the event is well formed enough to be stored.
func (e Event) Validate() error {
	switch {
	case strings.TrimSpace(e.ID) == "":
		return fmt.Errorf("%w: id is required", ErrInvalidEvent)
	case strings.TrimSpace(e.Type) == "":
		return fmt.Errorf("%w: type is required", ErrInvalidEvent)
	case len(e.Payload) == 0:
		return fmt.Errorf("%w: payload is required", ErrInvalidEvent)
	case !json.Valid(e.Payload):
		return fmt.Errorf("%w: payload is not valid json", ErrInvalidEvent)
	}
	return nil
}

// Endpoint is a customer-owned URL that wants to receive some of your events.
type Endpoint struct {
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	Secret      string    `json:"-"`
	EventTypes  []string  `json:"event_types"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"created_at"`
	MaxAttempts int       `json:"max_attempts"`
}

// Validate checks the fields an operator can get wrong when registering an
// endpoint.
func (ep Endpoint) Validate() error {
	if strings.TrimSpace(ep.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidEndpoint)
	}
	if ep.Secret == "" {
		return fmt.Errorf("%w: secret is required", ErrInvalidEndpoint)
	}

	parsed, err := url.Parse(ep.URL)
	if err != nil {
		return fmt.Errorf("%w: url is not parsable: %v", ErrInvalidEndpoint, err)
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return fmt.Errorf("%w: url must use http or https", ErrInvalidEndpoint)
	}
	if parsed.Host == "" {
		return fmt.Errorf("%w: url must contain a host", ErrInvalidEndpoint)
	}
	if ep.MaxAttempts < 0 {
		return fmt.Errorf("%w: max attempts cannot be negative", ErrInvalidEndpoint)
	}

	return nil
}

// Subscribes reports whether this endpoint wants the given event type.
// An empty EventTypes slice means "send me everything".
func (ep Endpoint) Subscribes(eventType string) bool {
	if !ep.Active {
		return false
	}
	if len(ep.EventTypes) == 0 {
		return true
	}
	for _, t := range ep.EventTypes {
		if t == eventType {
			return true
		}
	}
	return false
}

// DeliveryStatus is the state of one (event, endpoint) pair in its lifecycle.
type DeliveryStatus string

const (
	StatusPending   DeliveryStatus = "pending"
	StatusInFlight  DeliveryStatus = "in_flight"
	StatusSucceeded DeliveryStatus = "succeeded"
	StatusFailed    DeliveryStatus = "failed"
)

// IsTerminal reports whether no further work will ever happen for this status.
func (s DeliveryStatus) IsTerminal() bool {
	return s == StatusSucceeded || s == StatusFailed
}

// Default retry policy, used when an endpoint does not override it.
const (
	DefaultMaxAttempts = 8
	baseRetryDelay     = 10 * time.Second
	maxRetryDelay      = 6 * time.Hour
)

// Delivery is the unit of work for the sender: "push event X to endpoint Y".
// Unlike Event, it is mutable — every attempt updates it.
type Delivery struct {
	ID             string         `json:"id"`
	EventID        string         `json:"event_id"`
	EndpointID     string         `json:"endpoint_id"`
	Status         DeliveryStatus `json:"status"`
	Attempt        int            `json:"attempt"`
	MaxAttempts    int            `json:"max_attempts"`
	NextAttemptAt  time.Time      `json:"next_attempt_at"`
	LastStatusCode int            `json:"last_status_code,omitempty"`
	LastError      string         `json:"last_error,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	CompletedAt    *time.Time     `json:"completed_at,omitempty"`
}

// NewDelivery builds the first, not-yet-attempted delivery of an event to an
// endpoint. The caller supplies the id and the clock so the function stays
// deterministic and easy to test.
func NewDelivery(id string, event Event, endpoint Endpoint, now time.Time) Delivery {
	maxAttempts := endpoint.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}

	return Delivery{
		ID:            id,
		EventID:       event.ID,
		EndpointID:    endpoint.ID,
		Status:        StatusPending,
		Attempt:       0,
		MaxAttempts:   maxAttempts,
		NextAttemptAt: now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

// IsDue reports whether the worker may pick this delivery up right now.
func (d Delivery) IsDue(now time.Time) bool {
	return d.Status == StatusPending && !now.Before(d.NextAttemptAt)
}

// MarkSucceeded closes the delivery after a 2xx response.
func (d *Delivery) MarkSucceeded(statusCode int, now time.Time) {
	d.Attempt++
	d.Status = StatusSucceeded
	d.LastStatusCode = statusCode
	d.LastError = ""
	d.UpdatedAt = now
	d.CompletedAt = &now
}

// MarkFailed records a failed attempt and either schedules a retry or gives up
// for good once MaxAttempts is reached.
func (d *Delivery) MarkFailed(statusCode int, cause error, now time.Time) {
	d.Attempt++
	d.LastStatusCode = statusCode
	if cause != nil {
		d.LastError = cause.Error()
	}
	d.UpdatedAt = now

	if d.Attempt >= d.MaxAttempts {
		d.Status = StatusFailed
		d.CompletedAt = &now
		return
	}

	d.Status = StatusPending
	d.NextAttemptAt = now.Add(BackoffDelay(d.Attempt))
}

// MarkAbandoned gives up on the delivery immediately, without consuming an
// attempt: used when retrying can never help (e.g. the endpoint was disabled).
func (d *Delivery) MarkAbandoned(cause error, now time.Time) {
	d.Status = StatusFailed
	if cause != nil {
		d.LastError = cause.Error()
	}
	d.UpdatedAt = now
	d.CompletedAt = &now
}

// ErrNotRetryable is returned by Requeue for deliveries that are not failed.
var ErrNotRetryable = errors.New("webhooks: only failed deliveries can be retried")

// Requeue gives a dead delivery a fresh set of attempts, starting now. It is
// the operator's "redeliver" button once the customer fixed their endpoint.
func (d *Delivery) Requeue(now time.Time) error {
	if d.Status != StatusFailed {
		return ErrNotRetryable
	}
	d.Status = StatusPending
	d.Attempt = 0
	d.NextAttemptAt = now
	d.UpdatedAt = now
	d.CompletedAt = nil
	return nil
}

// BackoffDelay returns how long to wait after the given attempt number before
// trying again: 10s, 20s, 40s, 80s, ... doubling every time and capped at
// maxRetryDelay.
func BackoffDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}

	delay := baseRetryDelay
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= maxRetryDelay {
			return maxRetryDelay
		}
	}
	return delay
}
