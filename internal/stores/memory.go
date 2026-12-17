package stores

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"Webhook-engine/internal/webhooks"
)

// Memory is an in-process Store. It is safe for concurrent use and is meant
// for tests and local experiments: everything is lost on restart.
type Memory struct {
	mu         sync.Mutex
	endpoints  map[string]webhooks.Endpoint
	events     map[string]webhooks.Event
	deliveries map[string]webhooks.Delivery
}

var _ Store = (*Memory)(nil)

func NewMemory() *Memory {
	return &Memory{
		endpoints:  make(map[string]webhooks.Endpoint),
		events:     make(map[string]webhooks.Event),
		deliveries: make(map[string]webhooks.Delivery),
	}
}

func (m *Memory) CreateEndpoint(_ context.Context, ep webhooks.Endpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.endpoints[ep.ID]; ok {
		return ErrDuplicate
	}
	m.endpoints[ep.ID] = cloneEndpoint(ep)
	return nil
}

func (m *Memory) GetEndpoint(_ context.Context, id string) (webhooks.Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ep, ok := m.endpoints[id]
	if !ok {
		return webhooks.Endpoint{}, ErrNotFound
	}
	return cloneEndpoint(ep), nil
}

func (m *Memory) ListEndpoints(_ context.Context) ([]webhooks.Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]webhooks.Endpoint, 0, len(m.endpoints))
	for _, ep := range m.endpoints {
		out = append(out, cloneEndpoint(ep))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *Memory) UpdateEndpoint(_ context.Context, ep webhooks.Endpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.endpoints[ep.ID]; !ok {
		return ErrNotFound
	}
	m.endpoints[ep.ID] = cloneEndpoint(ep)
	return nil
}

func (m *Memory) CreateEvent(_ context.Context, event webhooks.Event, deliveries []webhooks.Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.events[event.ID]; ok {
		return ErrDuplicate
	}
	// Validate everything first so a failure leaves no partial state behind,
	// mirroring the Postgres transaction.
	seen := make(map[string]bool, len(deliveries))
	for _, d := range deliveries {
		if _, ok := m.deliveries[d.ID]; ok {
			return ErrDuplicate
		}
		if _, ok := m.endpoints[d.EndpointID]; !ok {
			return ErrNotFound
		}
		if seen[d.EndpointID] {
			return ErrDuplicate
		}
		seen[d.EndpointID] = true
	}

	event.Payload = slices.Clone(event.Payload)
	m.events[event.ID] = event
	for _, d := range deliveries {
		m.deliveries[d.ID] = cloneDelivery(d)
	}
	return nil
}

func (m *Memory) GetEvent(_ context.Context, id string) (webhooks.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	e, ok := m.events[id]
	if !ok {
		return webhooks.Event{}, ErrNotFound
	}
	e.Payload = slices.Clone(e.Payload)
	return e, nil
}

func (m *Memory) GetDelivery(_ context.Context, id string) (webhooks.Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	d, ok := m.deliveries[id]
	if !ok {
		return webhooks.Delivery{}, ErrNotFound
	}
	return cloneDelivery(d), nil
}

func (m *Memory) ListDeliveries(_ context.Context, f DeliveryFilter) ([]webhooks.Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]webhooks.Delivery, 0)
	for _, d := range m.deliveries {
		if f.EventID != "" && d.EventID != f.EventID {
			continue
		}
		if f.EndpointID != "" && d.EndpointID != f.EndpointID {
			continue
		}
		if f.Status != "" && d.Status != f.Status {
			continue
		}
		out = append(out, cloneDelivery(d))
	}
	// Newest first, like the Postgres implementation.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit := normalizeLimit(f.Limit); len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) UpdateDelivery(_ context.Context, d webhooks.Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.deliveries[d.ID]; !ok {
		return ErrNotFound
	}
	m.deliveries[d.ID] = cloneDelivery(d)
	return nil
}

func (m *Memory) ClaimDueDeliveries(_ context.Context, now time.Time, limit int) ([]webhooks.Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var due []webhooks.Delivery
	for _, d := range m.deliveries {
		if d.IsDue(now) {
			due = append(due, d)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		return due[i].NextAttemptAt.Before(due[j].NextAttemptAt)
	})
	if limit > 0 && len(due) > limit {
		due = due[:limit]
	}

	for i := range due {
		due[i].Status = webhooks.StatusInFlight
		due[i].UpdatedAt = now
		m.deliveries[due[i].ID] = due[i]
		due[i] = cloneDelivery(due[i])
	}
	return due, nil
}

func (m *Memory) RequeueStale(_ context.Context, cutoff, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	n := 0
	for id, d := range m.deliveries {
		if d.Status == webhooks.StatusInFlight && d.UpdatedAt.Before(cutoff) {
			d.Status = webhooks.StatusPending
			d.UpdatedAt = now
			m.deliveries[id] = d
			n++
		}
	}
	return n, nil
}

func cloneEndpoint(ep webhooks.Endpoint) webhooks.Endpoint {
	ep.EventTypes = slices.Clone(ep.EventTypes)
	if ep.EventTypes == nil {
		ep.EventTypes = []string{}
	}
	return ep
}

func cloneDelivery(d webhooks.Delivery) webhooks.Delivery {
	if d.CompletedAt != nil {
		t := *d.CompletedAt
		d.CompletedAt = &t
	}
	return d
}
