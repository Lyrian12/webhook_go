package main

import (
	"errors"
	"fmt"
	"net/http"

	"Webhook-engine/internal/stores"
	"Webhook-engine/internal/webhooks"
)

// GET /v1/deliveries?event_id=&endpoint_id=&status=&limit=
func (app *application) listDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	status := webhooks.DeliveryStatus(q.Get("status"))
	switch status {
	case "", webhooks.StatusPending, webhooks.StatusInFlight, webhooks.StatusSucceeded, webhooks.StatusFailed:
	default:
		app.badRequestResponse(w, fmt.Errorf("status must be one of %s, %s, %s, %s",
			webhooks.StatusPending, webhooks.StatusInFlight, webhooks.StatusSucceeded, webhooks.StatusFailed))
		return
	}

	limit, err := queryInt(r, "limit", stores.DefaultListLimit)
	if err != nil {
		app.badRequestResponse(w, err)
		return
	}

	deliveries, err := app.store.ListDeliveries(r.Context(), stores.DeliveryFilter{
		EventID:    q.Get("event_id"),
		EndpointID: q.Get("endpoint_id"),
		Status:     status,
		Limit:      limit,
	})
	if err != nil {
		app.serverErrorResponse(w, r, err)
		return
	}
	app.writeJSON(w, http.StatusOK, envelope{"deliveries": deliveries})
}

// GET /v1/deliveries/:id
func (app *application) getDelivery(w http.ResponseWriter, r *http.Request) {
	d, err := app.store.GetDelivery(r.Context(), pathParam(r, "id"))
	if err != nil {
		app.storeError(w, r, err)
		return
	}
	app.writeJSON(w, http.StatusOK, envelope{"delivery": d})
}

// POST /v1/deliveries/:id/retry
//
// Gives a permanently failed delivery a fresh set of attempts, starting now.
func (app *application) retryDelivery(w http.ResponseWriter, r *http.Request) {
	d, err := app.store.GetDelivery(r.Context(), pathParam(r, "id"))
	if err != nil {
		app.storeError(w, r, err)
		return
	}

	if err := d.Requeue(app.now()); err != nil {
		if errors.Is(err, webhooks.ErrNotRetryable) {
			app.conflictResponse(w, fmt.Sprintf("delivery is %s: only failed deliveries can be retried", d.Status))
			return
		}
		app.serverErrorResponse(w, r, err)
		return
	}

	if err := app.store.UpdateDelivery(r.Context(), d); err != nil {
		app.storeError(w, r, err)
		return
	}

	app.logger.Info("delivery requeued manually", "delivery_id", d.ID, "subject", subject(r))
	app.writeJSON(w, http.StatusAccepted, envelope{"delivery": d})
}
