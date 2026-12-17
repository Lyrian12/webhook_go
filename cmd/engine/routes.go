package main

import (
	"net/http"

	"github.com/julienschmidt/httprouter"
)

func (app *application) routes() http.Handler {
	router := httprouter.New()

	router.NotFound = http.HandlerFunc(app.notFound)
	router.MethodNotAllowed = http.HandlerFunc(app.methodNotAllowed)

	// The healthcheck stays public so load balancers can probe it.
	router.HandlerFunc(http.MethodGet, "/v1/healthcheck", app.healthcheck)

	// Everything else needs a bearer token (see middleware.go).
	router.HandlerFunc(http.MethodPost, "/v1/endpoints", app.requireAuth(app.createEndpoint))
	router.HandlerFunc(http.MethodGet, "/v1/endpoints", app.requireAuth(app.listEndpoints))
	router.HandlerFunc(http.MethodGet, "/v1/endpoints/:id", app.requireAuth(app.getEndpoint))
	router.HandlerFunc(http.MethodPatch, "/v1/endpoints/:id", app.requireAuth(app.updateEndpoint))

	router.HandlerFunc(http.MethodPost, "/v1/events", app.requireAuth(app.createEvent))
	router.HandlerFunc(http.MethodGet, "/v1/events/:id", app.requireAuth(app.getEvent))
	router.HandlerFunc(http.MethodGet, "/v1/events/:id/deliveries", app.requireAuth(app.listEventDeliveries))

	router.HandlerFunc(http.MethodGet, "/v1/deliveries", app.requireAuth(app.listDeliveries))
	router.HandlerFunc(http.MethodGet, "/v1/deliveries/:id", app.requireAuth(app.getDelivery))
	router.HandlerFunc(http.MethodPost, "/v1/deliveries/:id/retry", app.requireAuth(app.retryDelivery))

	return router
}
