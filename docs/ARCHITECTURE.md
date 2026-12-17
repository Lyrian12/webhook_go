# Architecture

This document describes how the engine is built, and why it is built that way.
For usage see the [README](../README.md); for testing see [TESTING.md](TESTING.md).

## Layers

The code follows the layout that was already in place. Dependencies only point
downward:

```
cmd/engine  (HTTP handlers, wiring)      cmd/receiver
      │                │
      │                ▼
      │       internal/dispatcher  (sending, retries)
      │                │
      ▼                ▼
internal/stores  (Store interface: Postgres | Memory)
      │
      ▼
internal/webhooks  (pure domain: no I/O, no clock, no database)
```

| Package               | Responsibility                                                                                                                                                                                                                |
|-----------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `internal/webhooks`   | `Event`, `Endpoint` and `Delivery` with their rules: validation, subscription matching, the delivery state machine, backoff, signing (`signer.go`) and id generation (`ids.go`). Every function takes `now` as an argument, so it is deterministic. |
| `internal/stores`     | The `Store` interface, plus `Postgres` (production) and `Memory` (tests). Errors are normalised to the sentinels `ErrNotFound` and `ErrDuplicate`.                                                                             |
| `internal/dispatcher` | The background worker. It declares the small `Store` subset it needs, so it does not depend on the concrete stores.                                                                                                           |
| `internal/auth`       | Issues and verifies the JWT bearer tokens of the management API, with `github.com/golang-jwt/jwt/v5`. Used by `cmd/engine` (verify) and `cmd/token` (issue). |
| `cmd/engine`          | Flags, logger, DB pool, HTTP routes and handlers. Handlers are methods on `application`, as `healthcheck` already was, and share helpers in `helpers.go`.                                                                       |

## The delivery lifecycle

A `Delivery` is the unit of work "send event X to endpoint Y". Its states are
defined in `types.go`:

```
              claim (dispatcher)            2xx
  pending ─────────────────────▶ in_flight ─────────▶ succeeded
     ▲                              │
     │  non-2xx / error,            │ non-2xx / error,
     │  attempts left               │ attempts exhausted
     └──────────────────────────────┤ (or endpoint disabled)
       next_attempt_at += backoff   ▼
                                  failed ──── POST /retry ───▶ pending
```

- `MarkSucceeded` and `MarkFailed` were already there, and they hold the retry
  policy. The dispatcher only calls them. I added two methods:
  - `MarkAbandoned` makes a delivery fail without using up an attempt. It is
    used when the endpoint has been disabled.
  - `Requeue` resets a `failed` delivery for a manual retry. It refuses any
    other status (`ErrNotRetryable`).
- Backoff: 10s × 2^(attempt-1), capped at 6h. Defaults to 8 attempts, which can
  be overridden per endpoint with `max_attempts`.

## Publishing an event (fan-out)

`POST /v1/events` (`cmd/engine/events.go`):

1. Validate the event, generating an `evt_…` id if none was given.
2. Load the endpoints and keep those where `Subscribes(type)` is true (active,
   and listening to that type or to everything).
3. `store.CreateEvent(event, deliveries)` inserts the event and all its
   deliveries in **one transaction**. You never get an event with only some of
   its deliveries.
4. Reply `202 Accepted`. Nothing is sent inline, so publishing stays fast and
   does not depend on customer endpoints being up.

Because the event id is the primary key, a client-supplied id is an
idempotency key: a duplicate gets `409` and nothing is created.

## The dispatcher

`internal/dispatcher/dispatcher.go` runs in the engine process, unless the
engine is started with `-dispatcher=false`. Each tick does three things:

1. **Recover:** `RequeueStale` puts back to `pending` every `in_flight` row not
   updated for 5 minutes. Those were claimed by a process that crashed.
2. **Claim:** `ClaimDueDeliveries` runs, in one statement:
   ```sql
   UPDATE deliveries SET status='in_flight', updated_at=$now
   WHERE id IN (SELECT id FROM deliveries
                WHERE status='pending' AND next_attempt_at <= $now
                ORDER BY next_attempt_at LIMIT $n
                FOR UPDATE SKIP LOCKED)
   RETURNING …
   ```
   This query uses the existing partial index `deliveries_due_idx`.
   `SKIP LOCKED` lets several engine instances poll in parallel without ever
   claiming the same row.
3. **Send:** up to `-workers` requests run in parallel. Each request is signed
   and POSTed, and the outcome is written back with `UpdateDelivery`.

If a batch comes back full, the next tick starts immediately so a backlog
drains quickly. Otherwise the dispatcher sleeps for `-poll-interval`.

### Choices worth knowing

- **At-least-once delivery.** A crash between "endpoint answered 200" and
  "row updated" means that delivery is sent again after recovery. That is the
  normal trade-off for webhooks, so receivers de-duplicate on
  `X-Webhook-Event-Id`.
- **Graceful shutdown.** On SIGINT/SIGTERM the HTTP server drains, the
  dispatcher stops claiming new work, and attempts already in progress finish
  with their own timeout, using `context.WithoutCancel`. This means they don't
  sit `in_flight` until the 5 minute recovery.
- **No redirects.** A 3xx response is a failure. Following redirects could send
  signed payloads to hosts the customer never registered.
- **The response body is drained only up to 64 KiB.** A hostile endpoint can't
  make the worker read without limit.
- **Signature format** `t=<unix>,v1=<hex>`. The timestamp is inside the signed
  content, which lets receivers reject replays. `Verify` accepts several `v1`
  values, which leaves room for secret rotation later.

## The HTTP layer

Handlers live in `cmd/engine`, one file per resource (`endpoints.go`,
`events.go`, `deliveries.go`), next to the existing `handlers.go`. Shared
helpers are in `helpers.go`:

- `readJSON` caps the body at 1 MiB, rejects unknown fields, rejects more than
  one JSON value, and turns decoder errors into readable messages.
- `errorResponse` and its variants keep the existing `{"error": "..."}` shape
  used by `notFound` and `methodNotAllowed`.
- `storeError` maps `stores.ErrNotFound` → 404, `ErrDuplicate` → 409, and
  anything else → 500, which is logged with the full error.
- `app.now()` is the single clock. Tests replace it through `application.clock`.

## Authentication

The management API (everything but `/v1/healthcheck`) needs an
`Authorization: Bearer <JWT>` header. `requireAuth` in
`cmd/engine/middleware.go` wraps each route in `routes.go`, and puts the token's
`sub` in the request context. Handlers log it as `subject`.

- **Library:** `github.com/golang-jwt/jwt/v5`, the de-facto standard JWT
  library in Go (it is what the Echo, Fiber and Gin JWT middlewares build on).
- **HS256 with a shared secret** (`WEBHOOK_JWT_SECRET`, ≥ 32 bytes). The callers
  are our own services, so a symmetric key is enough. There is no key server to
  run. It is read from the environment, not a flag, so it doesn't show in `ps`.
- **Strict parsing.** `WithValidMethods([HS256])` blocks algorithm confusion
  and `alg=none`. `WithExpirationRequired`, `WithIssuer` and `WithAudience` make
  `exp`, `iss` and `aud` mandatory, so a token for another service, or one
  that never expires, is refused. `sub` is required too.
- **Secure by default.** The engine won't start without a secret. Turning
  auth off takes an explicit `-auth=false`, and that logs a warning.
- **Uniform 401s.** Every failure gives the client the same message, plus a
  `WWW-Authenticate: Bearer` header. The real reason is only logged.
- `cmd/token` issues tokens with the same package.

Limits for now: any valid token may call every route (no scopes), and a token
can't be revoked on its own. Keep TTLs short, or rotate the secret to revoke
everything.

## Database

The tables were already in `webhookdb`. `migrations/001_init.sql` reproduces
them exactly, with `IF NOT EXISTS`, so the schema now lives in the repo too.
`docker-compose.yaml` mounts that folder into `/docker-entrypoint-initdb.d`, so
a fresh volume is initialised automatically.

Implementation notes for `stores/postgres.go`:

- `jsonb` is sent as a `string`. lib/pq would encode a `[]byte` as `bytea`.
- `event_types` is never sent as `NULL`. `pq.Array(nil)` produces NULL, so a
  nil slice is normalised to `{}` first.
- Unique violations (`23505`) become `ErrDuplicate`. Foreign key violations
  (`23503`) become `ErrNotFound`.

## Changes to existing files

- `internal/webhooks/types.go`: added `MarkAbandoned`, `Requeue` and
  `ErrNotRetryable`. Nothing existing changed.
- `internal/webhooks/signer.go` and `internal/stores/memory.go` were empty and
  now have their implementations.
- `cmd/engine/main.go`: added the `store` and `clock` fields on `application`,
  the dispatcher flags, and the dispatcher goroutine with a clean shutdown.
- `cmd/engine/routes.go`: added the new routes.
- `cmd/receiver/main.go`: added `-secret`, `-status` and `-fail-first`, and
  logs the webhook headers.
- `docker-compose.yaml`: mounts `migrations/`, adds a Postgres healthcheck, and an `engine`
  service (profile `app`) built from the multi-stage `Dockerfile` (distroless, non-root).
- The empty `internal/Dispatcher` folder is replaced by `internal/dispatcher`.
  Go package paths are conventionally lowercase.

## Possible next steps

- Endpoint secret rotation (`POST /v1/endpoints/:id/rotate-secret`), keeping
  the old secret valid for a grace period by sending two `v1` values.
- Scopes in the API token (e.g. `events:write` for publishers only, `endpoints:admin`),
  or RS256/EdDSA keys via JWKS if tokens should come from an external identity provider.
- Per-endpoint circuit breaker, so a dead endpoint doesn't take up worker slots.
- A retention job for old events and deliveries.
- Metrics (attempts, success rate, queue depth: `SELECT count(*) FROM deliveries WHERE status='pending'`).
