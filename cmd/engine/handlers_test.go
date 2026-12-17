package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Webhook-engine/internal/auth"
	"Webhook-engine/internal/stores"
	"Webhook-engine/internal/webhooks"
)

var (
	testNow  = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	testAuth = auth.Config{
		Secret:   []byte(strings.Repeat("k", auth.MinSecretLength)),
		Issuer:   auth.DefaultIssuer,
		Audience: auth.DefaultAudience,
	}
)

// newTestApp returns an application backed by the in-memory store and a
// fixed clock, with authentication on: no database is needed.
func newTestApp(t *testing.T) (*application, *stores.Memory) {
	t.Helper()
	store := stores.NewMemory()
	clock := func() time.Time { return testNow }
	verifier, err := auth.NewVerifier(testAuth, clock)
	if err != nil {
		t.Fatal(err)
	}
	return &application{
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:    store,
		clock:    clock,
		verifier: verifier,
	}, store
}

// validToken is a token the test app accepts.
func validToken(t *testing.T) string {
	t.Helper()
	tok, err := auth.Issue(testAuth, "test-suite", time.Hour, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

type response struct {
	status int
	header http.Header
	body   map[string]json.RawMessage
}

// do sends an authenticated request.
func do(t *testing.T, h http.Handler, method, path, body string) response {
	t.Helper()
	return doAs(t, h, "Bearer "+validToken(t), method, path, body)
}

// doAs sends a request with the given Authorization header ("" for none).
func doAs(t *testing.T, h http.Handler, authorization, method, path, body string) response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := response{status: rec.Code, header: rec.Header()}
	if err := json.Unmarshal(rec.Body.Bytes(), &res.body); err != nil {
		t.Fatalf("%s %s: response is not a JSON object: %q", method, path, rec.Body.String())
	}
	return res
}

func (r response) decode(t *testing.T, key string, dst any) {
	t.Helper()
	raw, ok := r.body[key]
	if !ok {
		t.Fatalf("response has no %q key: %v", key, r.body)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatal(err)
	}
}

func createEndpoint(t *testing.T, h http.Handler, body string) endpointResponse {
	t.Helper()
	res := do(t, h, http.MethodPost, "/v1/endpoints", body)
	if res.status != http.StatusCreated {
		t.Fatalf("create endpoint: want 201, got %d: %v", res.status, res.body)
	}
	var ep endpointResponse
	res.decode(t, "endpoint", &ep)
	return ep
}

func TestCreateEndpoint(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	ep := createEndpoint(t, h, `{"url":"https://example.com/hook","event_types":["invoice.paid"]}`)

	if !strings.HasPrefix(ep.ID, "ep_") || !strings.HasPrefix(ep.Secret, "whsec_") {
		t.Fatalf("want generated id and secret, got %+v", ep)
	}
	if !ep.Active || ep.MaxAttempts != webhooks.DefaultMaxAttempts {
		t.Fatalf("want defaults active=true max_attempts=%d, got %+v", webhooks.DefaultMaxAttempts, ep)
	}

	// The secret is only shown at creation time.
	res := do(t, h, http.MethodGet, "/v1/endpoints/"+ep.ID, "")
	if res.status != http.StatusOK {
		t.Fatalf("get endpoint: want 200, got %d", res.status)
	}
	if strings.Contains(string(res.body["endpoint"]), "whsec_") {
		t.Fatalf("secret leaked by GET: %s", res.body["endpoint"])
	}
}

func TestCreateEndpointRejectsBadInput(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	tests := []struct {
		name string
		body string
		want int
	}{
		{"broken json", `{"url":`, http.StatusBadRequest},
		{"unknown field", `{"url":"https://x.io","color":"red"}`, http.StatusBadRequest},
		{"empty body", ``, http.StatusBadRequest},
		{"bad scheme", `{"url":"ftp://x.io"}`, http.StatusUnprocessableEntity},
		{"no host", `{"url":"https://"}`, http.StatusUnprocessableEntity},
		{"negative attempts", `{"url":"https://x.io","max_attempts":-1}`, http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := do(t, h, http.MethodPost, "/v1/endpoints", tt.body)
			if res.status != tt.want {
				t.Fatalf("want %d, got %d: %v", tt.want, res.status, res.body)
			}
			if _, ok := res.body["error"]; !ok {
				t.Fatalf("want an error message, got %v", res.body)
			}
		})
	}
}

func TestUpdateEndpoint(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()
	ep := createEndpoint(t, h, `{"url":"https://example.com/hook"}`)

	res := do(t, h, http.MethodPatch, "/v1/endpoints/"+ep.ID, `{"active":false,"event_types":["user.created"]}`)
	if res.status != http.StatusOK {
		t.Fatalf("want 200, got %d: %v", res.status, res.body)
	}
	var got webhooks.Endpoint
	res.decode(t, "endpoint", &got)
	if got.Active || len(got.EventTypes) != 1 || got.URL != "https://example.com/hook" {
		t.Fatalf("unexpected endpoint after patch: %+v", got)
	}

	if res := do(t, h, http.MethodPatch, "/v1/endpoints/"+ep.ID, `{"url":"nope"}`); res.status != http.StatusUnprocessableEntity {
		t.Fatalf("want 422 for invalid url, got %d", res.status)
	}
	if res := do(t, h, http.MethodPatch, "/v1/endpoints/ep_missing", `{"active":true}`); res.status != http.StatusNotFound {
		t.Fatalf("want 404, got %d", res.status)
	}
}

func TestPublishEventFansOutToSubscribers(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	all := createEndpoint(t, h, `{"url":"https://a.example/hook"}`)
	invoices := createEndpoint(t, h, `{"url":"https://b.example/hook","event_types":["invoice.paid"]}`)
	createEndpoint(t, h, `{"url":"https://c.example/hook","event_types":["user.created"]}`)
	createEndpoint(t, h, `{"url":"https://d.example/hook","active":false}`)

	res := do(t, h, http.MethodPost, "/v1/events", `{"type":"invoice.paid","payload":{"amount":42}}`)
	if res.status != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %v", res.status, res.body)
	}

	var event webhooks.Event
	res.decode(t, "event", &event)
	var deliveries []webhooks.Delivery
	res.decode(t, "deliveries", &deliveries)

	if !strings.HasPrefix(event.ID, "evt_") {
		t.Fatalf("want generated event id, got %q", event.ID)
	}
	got := map[string]bool{}
	for _, d := range deliveries {
		got[d.EndpointID] = true
		if d.Status != webhooks.StatusPending {
			t.Errorf("delivery %s: want pending, got %s", d.ID, d.Status)
		}
	}
	if len(deliveries) != 2 || !got[all.ID] || !got[invoices.ID] {
		t.Fatalf("want deliveries to the catch-all and invoice endpoints only, got %+v", deliveries)
	}

	res = do(t, h, http.MethodGet, "/v1/events/"+event.ID+"/deliveries", "")
	var listed []webhooks.Delivery
	res.decode(t, "deliveries", &listed)
	if len(listed) != 2 {
		t.Fatalf("want 2 deliveries listed for the event, got %d", len(listed))
	}
}

func TestPublishEventIsIdempotentOnID(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	body := `{"id":"order-123-paid","type":"invoice.paid","payload":{}}`
	if res := do(t, h, http.MethodPost, "/v1/events", body); res.status != http.StatusAccepted {
		t.Fatalf("first publish: want 202, got %d", res.status)
	}
	if res := do(t, h, http.MethodPost, "/v1/events", body); res.status != http.StatusConflict {
		t.Fatalf("second publish: want 409, got %d", res.status)
	}
}

func TestPublishEventRejectsBadInput(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	for _, body := range []string{
		`{"payload":{}}`,                   // no type
		`{"type":"invoice.paid"}`,          // no payload
		`{"type":"   ","payload":{"a":1}}`, // blank type
	} {
		if res := do(t, h, http.MethodPost, "/v1/events", body); res.status != http.StatusUnprocessableEntity {
			t.Errorf("%s: want 422, got %d", body, res.status)
		}
	}
	if res := do(t, h, http.MethodPost, "/v1/events", `{"type":"x","payload":{} } {}`); res.status != http.StatusBadRequest {
		t.Errorf("two JSON values: want 400, got %d", res.status)
	}
}

func TestDeliveriesListingAndRetry(t *testing.T) {
	app, store := newTestApp(t)
	h := app.routes()

	createEndpoint(t, h, `{"url":"https://a.example/hook","max_attempts":1}`)
	res := do(t, h, http.MethodPost, "/v1/events", `{"type":"invoice.paid","payload":{}}`)
	var deliveries []webhooks.Delivery
	res.decode(t, "deliveries", &deliveries)
	id := deliveries[0].ID

	// A pending delivery cannot be retried.
	if res := do(t, h, http.MethodPost, "/v1/deliveries/"+id+"/retry", ""); res.status != http.StatusConflict {
		t.Fatalf("retry pending: want 409, got %d", res.status)
	}

	// Make it fail permanently, as the dispatcher would.
	d, _ := store.GetDelivery(t.Context(), id)
	d.MarkFailed(500, io.ErrUnexpectedEOF, app.now())
	if err := store.UpdateDelivery(t.Context(), d); err != nil {
		t.Fatal(err)
	}

	res = do(t, h, http.MethodGet, "/v1/deliveries?status=failed", "")
	var failed []webhooks.Delivery
	res.decode(t, "deliveries", &failed)
	if len(failed) != 1 || failed[0].ID != id {
		t.Fatalf("want the failed delivery listed, got %+v", failed)
	}

	res = do(t, h, http.MethodPost, "/v1/deliveries/"+id+"/retry", "")
	if res.status != http.StatusAccepted {
		t.Fatalf("retry failed: want 202, got %d: %v", res.status, res.body)
	}
	var retried webhooks.Delivery
	res.decode(t, "delivery", &retried)
	if retried.Status != webhooks.StatusPending || retried.Attempt != 0 {
		t.Fatalf("want pending with attempts reset, got %+v", retried)
	}

	if res := do(t, h, http.MethodGet, "/v1/deliveries?status=bogus", ""); res.status != http.StatusBadRequest {
		t.Fatalf("bad status filter: want 400, got %d", res.status)
	}
	if res := do(t, h, http.MethodGet, "/v1/deliveries?limit=abc", ""); res.status != http.StatusBadRequest {
		t.Fatalf("bad limit: want 400, got %d", res.status)
	}
	if res := do(t, h, http.MethodGet, "/v1/deliveries/dlv_missing", ""); res.status != http.StatusNotFound {
		t.Fatalf("missing delivery: want 404, got %d", res.status)
	}
}

func TestRouterFallbacks(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	if res := do(t, h, http.MethodGet, "/v1/nope", ""); res.status != http.StatusNotFound {
		t.Fatalf("want 404, got %d", res.status)
	}
	if res := do(t, h, http.MethodDelete, "/v1/events", ""); res.status != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", res.status)
	}
}

func TestAuthentication(t *testing.T) {
	app, _ := newTestApp(t)
	h := app.routes()

	expired, err := auth.Issue(testAuth, "test-suite", time.Minute, testNow.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	foreign := testAuth
	foreign.Secret = []byte(strings.Repeat("z", auth.MinSecretLength))
	forged, err := auth.Issue(foreign, "attacker", time.Hour, testNow)
	if err != nil {
		t.Fatal(err)
	}

	protected := []struct{ method, path string }{
		{http.MethodPost, "/v1/endpoints"},
		{http.MethodGet, "/v1/endpoints"},
		{http.MethodGet, "/v1/endpoints/ep_x"},
		{http.MethodPatch, "/v1/endpoints/ep_x"},
		{http.MethodPost, "/v1/events"},
		{http.MethodGet, "/v1/events/evt_x"},
		{http.MethodGet, "/v1/events/evt_x/deliveries"},
		{http.MethodGet, "/v1/deliveries"},
		{http.MethodGet, "/v1/deliveries/dlv_x"},
		{http.MethodPost, "/v1/deliveries/dlv_x/retry"},
	}
	headers := map[string]string{
		"missing":       "",
		"wrong scheme":  "Basic " + validToken(t),
		"expired":       "Bearer " + expired,
		"wrong secret":  "Bearer " + forged,
		"garbage token": "Bearer not.a.token",
	}

	for _, rt := range protected {
		for name, header := range headers {
			res := doAs(t, h, header, rt.method, rt.path, `{}`)
			if res.status != http.StatusUnauthorized {
				t.Errorf("%s %s with %s token: want 401, got %d", rt.method, rt.path, name, res.status)
			}
			if res.header.Get("WWW-Authenticate") == "" {
				t.Errorf("%s %s: 401 without WWW-Authenticate header", rt.method, rt.path)
			}
		}
	}

	// A valid token gets through.
	if res := do(t, h, http.MethodGet, "/v1/endpoints", ""); res.status != http.StatusOK {
		t.Fatalf("valid token: want 200, got %d: %v", res.status, res.body)
	}
}

func TestAuthenticationCanBeDisabled(t *testing.T) {
	app, _ := newTestApp(t)
	app.verifier = nil // what -auth=false does
	if res := doAs(t, app.routes(), "", http.MethodGet, "/v1/endpoints", ""); res.status != http.StatusOK {
		t.Fatalf("auth disabled: want 200 without a token, got %d", res.status)
	}
}
