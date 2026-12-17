package main

import (
	"errors"
	"fmt"
	"net/http"

	"Webhook-engine/internal/stores"
	"Webhook-engine/internal/webhooks"
)

// endpointResponse is returned only on creation: it is the single time the
// signing secret is shown, because webhooks.Endpoint never serializes it.
type endpointResponse struct {
	webhooks.Endpoint
	Secret string `json:"secret"`
}

// POST /v1/endpoints
func (app *application) createEndpoint(w http.ResponseWriter, r *http.Request) {
	var input struct {
		URL         string   `json:"url"`
		Secret      string   `json:"secret"`
		EventTypes  []string `json:"event_types"`
		Active      *bool    `json:"active"`
		MaxAttempts int      `json:"max_attempts"`
	}
	if err := app.readJSON(w, r, &input); err != nil {
		app.badRequestResponse(w, err)
		return
	}

	ep := webhooks.Endpoint{
		ID:          webhooks.NewID("ep"),
		URL:         input.URL,
		Secret:      input.Secret,
		EventTypes:  input.EventTypes,
		Active:      true,
		CreatedAt:   app.now(),
		MaxAttempts: input.MaxAttempts,
	}
	if ep.Secret == "" {
		ep.Secret = webhooks.NewSecret()
	}
	if ep.EventTypes == nil {
		ep.EventTypes = []string{}
	}
	if input.Active != nil {
		ep.Active = *input.Active
	}
	if ep.MaxAttempts == 0 {
		ep.MaxAttempts = webhooks.DefaultMaxAttempts
	}

	if err := ep.Validate(); err != nil {
		app.failedValidationResponse(w, err)
		return
	}

	if err := app.store.CreateEndpoint(r.Context(), ep); err != nil {
		app.serverErrorResponse(w, r, err)
		return
	}

	app.logger.Info("endpoint created", "endpoint_id", ep.ID, "url", ep.URL, "subject", subject(r))
	w.Header().Set("Location", "/v1/endpoints/"+ep.ID)
	app.writeJSON(w, http.StatusCreated, envelope{"endpoint": endpointResponse{Endpoint: ep, Secret: ep.Secret}})
}

// GET /v1/endpoints
func (app *application) listEndpoints(w http.ResponseWriter, r *http.Request) {
	endpoints, err := app.store.ListEndpoints(r.Context())
	if err != nil {
		app.serverErrorResponse(w, r, err)
		return
	}
	app.writeJSON(w, http.StatusOK, envelope{"endpoints": endpoints})
}

// GET /v1/endpoints/:id
func (app *application) getEndpoint(w http.ResponseWriter, r *http.Request) {
	ep, err := app.store.GetEndpoint(r.Context(), pathParam(r, "id"))
	if err != nil {
		app.storeError(w, r, err)
		return
	}
	app.writeJSON(w, http.StatusOK, envelope{"endpoint": ep})
}

// PATCH /v1/endpoints/:id
//
// Only the fields present in the body are changed. Setting "active": false is
// how an endpoint is disabled: endpoints are never deleted because their
// delivery history references them.
func (app *application) updateEndpoint(w http.ResponseWriter, r *http.Request) {
	ep, err := app.store.GetEndpoint(r.Context(), pathParam(r, "id"))
	if err != nil {
		app.storeError(w, r, err)
		return
	}

	var input struct {
		URL         *string  `json:"url"`
		EventTypes  []string `json:"event_types"`
		Active      *bool    `json:"active"`
		MaxAttempts *int     `json:"max_attempts"`
	}
	if err := app.readJSON(w, r, &input); err != nil {
		app.badRequestResponse(w, err)
		return
	}

	if input.URL != nil {
		ep.URL = *input.URL
	}
	if input.EventTypes != nil {
		ep.EventTypes = input.EventTypes
	}
	if input.Active != nil {
		ep.Active = *input.Active
	}
	if input.MaxAttempts != nil {
		if *input.MaxAttempts == 0 {
			app.failedValidationResponse(w, fmt.Errorf("%w: max attempts must be at least 1", webhooks.ErrInvalidEndpoint))
			return
		}
		ep.MaxAttempts = *input.MaxAttempts
	}

	if err := ep.Validate(); err != nil {
		app.failedValidationResponse(w, err)
		return
	}

	if err := app.store.UpdateEndpoint(r.Context(), ep); err != nil {
		app.storeError(w, r, err)
		return
	}

	app.logger.Info("endpoint updated", "endpoint_id", ep.ID, "active", ep.Active, "subject", subject(r))
	app.writeJSON(w, http.StatusOK, envelope{"endpoint": ep})
}

// storeError maps store sentinel errors to HTTP responses.
func (app *application) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, stores.ErrNotFound):
		app.notFound(w, r)
	case errors.Is(err, stores.ErrDuplicate):
		app.conflictResponse(w, "a record with this id already exists")
	default:
		app.serverErrorResponse(w, r, err)
	}
}
