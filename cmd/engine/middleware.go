package main

import (
	"context"
	"errors"
	"net/http"

	"Webhook-engine/internal/auth"
)

type contextKey string

const subjectContextKey contextKey = "auth.subject"

// requireAuth rejects requests without a valid bearer token. When the engine
// runs with -auth=false, app.verifier is nil and every request is let through.
func (app *application) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if app.verifier == nil {
			next(w, r)
			return
		}

		claims, err := app.verifier.VerifyHeader(r.Header.Get("Authorization"))
		if err != nil {
			app.unauthorizedResponse(w, r, err)
			return
		}

		ctx := context.WithValue(r.Context(), subjectContextKey, claims.Subject)
		next(w, r.WithContext(ctx))
	}
}

// subject returns who made the request, as named by the token's sub claim.
func subject(r *http.Request) string {
	if s, ok := r.Context().Value(subjectContextKey).(string); ok {
		return s
	}
	return "anonymous"
}

func (app *application) unauthorizedResponse(w http.ResponseWriter, r *http.Request, err error) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="webhook-engine"`)
	message := "invalid or expired authentication token"
	if errors.Is(err, auth.ErrMissingToken) {
		message = "you must be authenticated to access this resource"
	} else {
		app.logger.Warn("rejected token", "error", err, "method", r.Method, "path", r.URL.Path, "remote_addr", r.RemoteAddr)
	}
	app.errorResponse(w, http.StatusUnauthorized, message)
}
