package main

import (
	"encoding/json"
	"errors"
	"net/http"

	"Webhook-engine/internal/stores"
	"Webhook-engine/internal/webhooks"
)

// POST /v1/events
//
// Records an event and fans it out: one pending delivery is created for every
// active endpoint subscribed to the event type. The dispatcher sends them in
// the background, so the response is 202 Accepted.
//
// "id" is optional. When the caller provides it, it acts as an idempotency
// key: publishing the same id twice returns 409 and creates nothing.
func (app *application) createEvent(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID      string          `json:"id"`
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := app.readJSON(w, r, &input); err != nil {
		app.badRequestResponse(w, err)
		return
	}

	now := app.now()
	event := webhooks.Event{
		ID:        input.ID,
		Type:      input.Type,
		Payload:   input.Payload,
		CreatedAt: now,
	}
	if event.ID == "" {
		event.ID = webhooks.NewID("evt")
	}
	if err := event.Validate(); err != nil {
		app.failedValidationResponse(w, err)
		return
	}

	endpoints, err := app.store.ListEndpoints(r.Context())
	if err != nil {
		app.serverErrorResponse(w, r, err)
		return
	}

	deliveries := make([]webhooks.Delivery, 0)
	for _, ep := range endpoints {
		if ep.Subscribes(event.Type) {
			deliveries = append(deliveries, webhooks.NewDelivery(webhooks.NewID("dlv"), event, ep, now))
		}
	}

	if err := app.store.CreateEvent(r.Context(), event, deliveries); err != nil {
		if errors.Is(err, stores.ErrDuplicate) {
			app.conflictResponse(w, "an event with this id already exists")
			return
		}
		app.serverErrorResponse(w, r, err)
		return
	}

	app.logger.Info("event published", "event_id", event.ID, "type", event.Type, "deliveries", len(deliveries), "subject", subject(r))
	w.Header().Set("Location", "/v1/events/"+event.ID)
	app.writeJSON(w, http.StatusAccepted, envelope{"event": event, "deliveries": deliveries})
}

// GET /v1/events/:id
func (app *application) getEvent(w http.ResponseWriter, r *http.Request) {
	event, err := app.store.GetEvent(r.Context(), pathParam(r, "id"))
	if err != nil {
		app.storeError(w, r, err)
		return
	}
	app.writeJSON(w, http.StatusOK, envelope{"event": event})
}

// GET /v1/events/:id/deliveries
func (app *application) listEventDeliveries(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	if _, err := app.store.GetEvent(r.Context(), id); err != nil {
		app.storeError(w, r, err)
		return
	}

	deliveries, err := app.store.ListDeliveries(r.Context(), stores.DeliveryFilter{EventID: id, Limit: stores.MaxListLimit})
	if err != nil {
		app.serverErrorResponse(w, r, err)
		return
	}
	app.writeJSON(w, http.StatusOK, envelope{"deliveries": deliveries})
}
