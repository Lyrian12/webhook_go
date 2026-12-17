# Testing

There are three levels of testing, from fastest to most realistic:

1. **Unit and API tests.** No database is needed. Run them always.
2. **The Postgres integration test.** It runs the store contract against a
   real database.
3. **A manual end-to-end check.** Engine, receiver and curl.

## 1. Unit and API tests

```bash
go test ./...
```

Expected output:

```
ok   Webhook-engine/cmd/engine           (API handlers)
?    Webhook-engine/cmd/receiver         [no test files]
?    Webhook-engine/cmd/token            [no test files]
ok   Webhook-engine/internal/auth        (token issuing and verification)
ok   Webhook-engine/internal/dispatcher  (sending, retries, recovery)
ok   Webhook-engine/internal/stores      (Memory store contract; Postgres skipped)
ok   Webhook-engine/internal/webhooks    (domain rules, signer)
```

If you have a C compiler (`gcc`) installed, also run `go test -race ./...` to
catch data races in the dispatcher.

What is covered:

| Package               | File                     | What it proves                                                                                                                                                                                                                                                                                                                                                                                     |
|-----------------------|--------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `internal/webhooks`   | `types_test.go`          | Validation, subscription matching, the delivery state machine, backoff (existing tests).                                                                                                                                                                                                                                                                                                          |
|                       | `signer_test.go`         | A signature round-trips. A wrong secret, tampered body, expired timestamp or malformed header is rejected. Several `v1` values are accepted. `Requeue` and `MarkAbandoned` behave correctly.                                                                                                                                                                                                       |
| `internal/stores`     | `store_contract_test.go` | One suite run against **both** stores: endpoint CRUD, `ErrDuplicate` and `ErrNotFound`, atomic `CreateEvent` (rolled back when an endpoint is unknown), claiming (only due rows, never twice), filters and limit, and recovery of stale `in_flight` rows.                                                                                                                                          |
| `internal/dispatcher` | `dispatcher_test.go`     | Uses a real local HTTP server and a fake clock. The body, headers and signature are correct and verifiable. A 500 schedules a retry at the right backoff, and it is not retried early. Attempts run out to `failed`, and a failed delivery is never sent again. A network error is recorded with status 0. A 302 is not followed. A disabled endpoint is abandoned without being called. A crashed `in_flight` delivery is recovered. `Run` stops on cancellation. |
| `internal/auth`       | `auth_test.go`           | A token round-trips. Expired, not-yet-valid, wrong secret, wrong issuer or audience, no `exp`, `alg=none`, another HMAC algorithm, tampered and garbage tokens are all rejected. The `Bearer` scheme is required. Short secrets are refused.                                                                                                                                                       |
| `cmd/engine`          | `handlers_test.go`       | Drives the real router with the in-memory store, sending a valid token. Endpoint creation and defaults. The secret is shown only once. 400 vs 422 validation. PATCH. Fan-out to subscribed active endpoints only. Idempotent event ids (409). Listing and filters. Manual retry (409 unless failed). 404 and 405. Every protected route answers 401 (with `WWW-Authenticate`) to a missing, wrong-scheme, expired, forged or garbage token; `-auth=false` lets requests through. |

Run a single test with, for example,
`go test ./internal/dispatcher -run TestFailedAttemptIsRetriedWithBackoff -v`.

## 2. Postgres integration test

This checks that the SQL in `stores/postgres.go` behaves exactly like the
in-memory store. It is skipped unless you give it a DSN:

```bash
docker compose up -d
WEBHOOK_TEST_DSN='postgres://admin:play22@localhost:5432/webhookdb?sslmode=disable' \
  go test ./internal/stores -run TestPostgresStore -v
```

Each sub-test creates a throwaway schema (`webhook_test_<n>`), applies
`migrations/001_init.sql` to it, and drops it at the end. **Your real tables
are never read or written.**

## 3. Manual end-to-end check

Use three terminals. The receiver verifies signatures and fails its first
request, so you see a retry happen.

```bash
# T1: fake customer endpoint
go run ./cmd/receiver -secret whsec_demo -fail-first 1

# T2: the engine
export WEBHOOK_JWT_SECRET=$(openssl rand -hex 32); echo $WEBHOOK_JWT_SECRET
go run ./cmd/engine
```

In T3:

```bash
# 0. A token (use the secret T2 printed)
export WEBHOOK_JWT_SECRET=<value from T2>
AUTH="Authorization: Bearer $(go run ./cmd/token -sub manual-test -ttl 8h)"

curl -s -o /dev/null -w '%{http_code}\n' localhost:4000/v1/endpoints
# → 401 (no token)

# 1. Health
curl -s localhost:4000/v1/healthcheck
# → {"status":"available"}

# 2. Register the receiver
curl -s -H "$AUTH" -X POST localhost:4000/v1/endpoints \
  -d '{"url":"http://localhost:4001/webhooks","secret":"whsec_demo","event_types":["invoice.paid"]}'
# → 201 with "id":"ep_…"

# 3. Publish an event with an idempotency id
curl -s -H "$AUTH" -X POST localhost:4000/v1/events \
  -d '{"id":"order-42-paid","type":"invoice.paid","payload":{"amount":4200}}'
# → 202 with one pending delivery

# 4. Publish it again
curl -s -H "$AUTH" -o /dev/null -w '%{http_code}\n' -X POST localhost:4000/v1/events \
  -d '{"id":"order-42-paid","type":"invoice.paid","payload":{}}'
# → 409

# 5. Watch the delivery
curl -s -H "$AUTH" localhost:4000/v1/events/order-42-paid/deliveries
```

What you should see:

| When          | Delivery state                                                                    | Receiver log (T1)                                    |
|---------------|-----------------------------------------------------------------------------------|------------------------------------------------------|
| right away    | `pending`, `attempt: 1`, `last_status_code: 500`, `next_attempt_at` ≈ now + 10s   | `webhook received … attempt=1 reply=500`             |
| after ~10 s   | `succeeded`, `attempt: 2`, `last_status_code: 200`, `completed_at` set            | `webhook received … attempt=2 signature_verified=true reply=200` |

The engine log (T2) shows `delivery attempt failed, retry scheduled` followed by
`delivery succeeded`.

### Other scenarios to try

**Bad signature, then permanent failure, then manual retry:**

```bash
EP=$(curl -s -H "$AUTH" -X POST localhost:4000/v1/endpoints \
  -d '{"url":"http://localhost:4001/webhooks","secret":"whsec_WRONG","max_attempts":1}' \
  | sed -E 's/.*"id":"([^"]+)".*/\1/')
curl -s -H "$AUTH" -X POST localhost:4000/v1/events -d '{"type":"user.created","payload":{}}'
sleep 2
curl -s -H "$AUTH" -H "$AUTH" 'localhost:4000/v1/deliveries?status=failed'      # last_status_code 401
# Fix the receiver side (or the secret), then:
curl -s -H "$AUTH" -X POST localhost:4000/v1/deliveries/<dlv_id>/retry   # → 202, back to pending
```

**Endpoint down.** Stop the receiver and publish an event. The delivery stays
`pending`, with `last_status_code` absent, a "connection refused" error, and a
growing `next_attempt_at`. Start the receiver again and the next attempt
succeeds.

**Disable an endpoint:**

```bash
curl -s -H "$AUTH" -X PATCH localhost:4000/v1/endpoints/$EP -d '{"active":false}'
```

New events no longer create deliveries for it. Deliveries that were already
pending become `failed` with `"last_error":"endpoint is inactive"`.

**Graceful shutdown.** Press `Ctrl+C` in T2. The log ends with
`dispatcher stopped` and `server stopped cleanly`.

**Inspect the database directly:**

```bash
docker exec -it postgres_dev psql -U admin -d webhookdb -c \
  "SELECT id, endpoint_id, status, attempt, last_status_code, next_attempt_at FROM deliveries ORDER BY created_at DESC LIMIT 10;"
```

### Clean up test data

The manual check writes real rows. To empty the tables (in the dev database
only):

```bash
docker exec -it postgres_dev psql -U admin -d webhookdb -c "TRUNCATE deliveries, events, endpoints;"
```
