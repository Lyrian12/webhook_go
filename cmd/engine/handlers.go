package main

import (
	"encoding/json"
	"net/http"
)

func (app *application) healthcheck(w http.ResponseWriter, r *http.Request) {
	status := "available"
	if err := app.db.PingContext(r.Context()); err != nil {
		app.logger.Error("database ping failed", "error", err)
		status = "degraded"
	}

	app.writeJSON(w, http.StatusOK, map[string]string{
		"status": status,
	})
}

func (app *application) notFound(w http.ResponseWriter, r *http.Request) {
	app.writeJSON(w, http.StatusNotFound, map[string]string{
		"error": "the requested resource could not be found",
	})
}

func (app *application) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	app.writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
		"error": "the method is not supported for this resource",
	})
}

func (app *application) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(data); err != nil {
		app.logger.Error("failed to write json response", "error", err)
	}
}
