// Package stores persists events, endpoints and deliveries.
//
// Two implementations satisfy Store: Postgres for production and Memory for
// tests and local experiments. Both pass the same contract test
// (store_contract_test.go), so they can be swapped freely.
package stores

import (
	"context"
	"errors"
	"time"

	"Webhook-engine/internal/webhooks"
)

var (
	// ErrNotFound is returned when the requested record does not exist.
	ErrNotFound = errors.New("stores: record not found")
	// ErrDuplicate is returned when a record with the same id already exists.
	ErrDuplicate = errors.New("stores: duplicate record")
)

// List limits shared by every implementation.
const (
	DefaultListLimit = 100
	MaxListLimit     = 1000
)

// DeliveryFilter narrows ListDeliveries. Zero-valued fields are ignored.
type DeliveryFilter struct {
	EventID    string
	EndpointID string
	Status     webhooks.DeliveryStatus
	Limit      int
}

// Store is everything the engine needs from persistence.
type Store interface {
	CreateEndpoint(ctx context.Context, ep webhooks.Endpoint) error
	GetEndpoint(ctx context.Context, id string) (webhooks.Endpoint, error)
	ListEndpoints(ctx context.Context) ([]webhooks.Endpoint, error)
	UpdateEndpoint(ctx context.Context, ep webhooks.Endpoint) error

	// CreateEvent stores an event together with its fan-out deliveries,
	// atomically: either all rows exist afterwards or none do.
	CreateEvent(ctx context.Context, event webhooks.Event, deliveries []webhooks.Delivery) error
	GetEvent(ctx context.Context, id string) (webhooks.Event, error)

	GetDelivery(ctx context.Context, id string) (webhooks.Delivery, error)
	ListDeliveries(ctx context.Context, filter DeliveryFilter) ([]webhooks.Delivery, error)
	UpdateDelivery(ctx context.Context, d webhooks.Delivery) error

	// ClaimDueDeliveries atomically moves up to limit pending deliveries whose
	// NextAttemptAt is not after now into the in_flight state and returns
	// them. Two concurrent callers never receive the same delivery.
	ClaimDueDeliveries(ctx context.Context, now time.Time, limit int) ([]webhooks.Delivery, error)

	// RequeueStale puts back to pending every in_flight delivery last updated
	// before cutoff: it recovers work claimed by a worker that crashed.
	RequeueStale(ctx context.Context, cutoff, now time.Time) (int, error)
}

func normalizeLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultListLimit
	case limit > MaxListLimit:
		return MaxListLimit
	default:
		return limit
	}
}
