# Webhook-engine

A small, reliable webhook delivery service written in Go.

Your application **publishes events** (`invoice.paid`, `user.created`, ...) to the
engine. The engine stores them in Postgres, works out which **endpoints**
(customer URLs) are subscribed, and **delivers** each event to each endpoint
with an HMAC signature. Failed deliveries are retried with exponential backoff
(10s, 20s, 40s ... capped at 6h, 8 attempts by default).

![Webhook-engine architecture: services publish events with a JWT, the engine stores them in Postgres, and the dispatcher delivers signed webhooks to customer endpoints with retries](docs/architecture.svg)

- **How it works inside:** [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
- **How to test it:** [docs/TESTING.md](docs/TESTING.md)

---

## 1. Requirements

- Go 1.27+
- Docker (for Postgres), or any Postgres 13+ reachable from the engine

## 2. Start the database

```bash
docker compose up -d
```

This starts Postgres 17 with database `webhookdb` (user `admin`, password
`play22`). On a **new** volume the schema in `migrations/001_init.sql` is
applied automatically. On an existing volume, apply it once by hand. It is
idempotent, so running it again is safe:

```bash
docker exec -i postgres_dev psql -U admin -d webhookdb < migrations/001_init.sql
```

## 3. Run the engine

The management API is protected by JWT bearer tokens (see
[Authentication](#authentication)), so the engine needs a signing secret of at
least 32 bytes:

```bash
export WEBHOOK_JWT_SECRET=$(openssl rand -hex 32)
go run ./cmd/engine
```

Without `WEBHOOK_JWT_SECRET` the engine refuses to start. For quick local
experiments you can switch authentication off with `-auth=false` (it logs a
warning).

It listens on `:4000` and runs the delivery dispatcher in the same process.

| Flag               | Default                                                              | Meaning                                         |
|--------------------|----------------------------------------------------------------------|-------------------------------------------------|
| `-addr`            | `:4000`                                                              | HTTP listen address                             |
| `-dsn`             | `postgres://admin:play22@localhost:5432/webhookdb?sslmode=disable`  | Postgres connection string                      |
| `-log-level`       | `info`                                                               | `debug`, `info`, `warn`, `error`                |
| `-log-format`      | `text`                                                               | `text` or `json`                                |
| `-dispatcher`      | `true`                                                               | run the delivery worker in this process         |
| `-poll-interval`   | `1s`                                                                 | how often to look for due deliveries            |
| `-batch-size`      | `50`                                                                 | deliveries claimed per poll                     |
| `-workers`         | `10`                                                                 | max parallel outgoing requests                  |
| `-request-timeout` | `10s`                                                                | timeout of one delivery attempt                 |
| `-auth`            | `true`                                                               | require a bearer JWT on the management API      |
| `-jwt-issuer`      | `webhook-engine`                                                     | required `iss` claim of API tokens              |
| `-jwt-audience`    | `webhook-engine-api`                                                 | required `aud` claim of API tokens              |

| Environment variable  | Meaning                                                                            |
|-----------------------|------------------------------------------------------------------------------------|
| `WEBHOOK_JWT_SECRET`  | HMAC key that signs API tokens (≥ 32 bytes). An env var, not a flag, so it doesn't show in `ps`. |

You can run several engine instances against the same database: deliveries are
claimed with `FOR UPDATE SKIP LOCKED`, so no two instances send the same one at
the same time. With `-dispatcher=false` an instance serves only the API.

Stop it with `Ctrl+C`. The server drains, and attempts already in progress
finish and save their result before the process exits.

### Or run it in Docker

The `Dockerfile` builds a small image (about 35 MB). It is based on distroless,
runs as a non-root user, and holds `engine` (the default command), `token`
and `receiver`. Compose starts the engine next to Postgres under the `app`
profile, so a plain `docker compose up -d` still starts only the database:

```bash
export WEBHOOK_JWT_SECRET=$(openssl rand -hex 32)
docker compose --profile app up -d --build     # engine on :4000, db on :5432

# issue a token with the binary inside the image
AUTH="Authorization: Bearer $(docker run --rm -e WEBHOOK_JWT_SECRET \
  --entrypoint /usr/local/bin/token webhook-engine:latest -sub me -ttl 8h)"
curl -s -H "$AUTH" localhost:4000/v1/endpoints

docker compose logs -f engine                  # JSON logs
docker compose --profile app down              # stop (data stays in the pg_data volume)
```

To run the image anywhere else, pass the secret and a DSN:

```bash
docker build -t webhook-engine .
docker run -p 4000:4000 -e WEBHOOK_JWT_SECRET=… webhook-engine \
  -dsn 'postgres://user:pass@db-host:5432/webhookdb?sslmode=require'
```

Flags after the image name replace the default `-addr :4000 -log-format json`.
`docker stop` sends SIGTERM, which triggers the graceful shutdown. Note that
inside a container, `localhost` is the container itself. An endpoint URL such
as `http://localhost:4001` won't reach a receiver on your machine. Use
`http://host.docker.internal:4001` instead.

## 4. Try it with the bundled receiver

`cmd/receiver` is a fake customer endpoint that logs what it gets.

```bash
# terminal 1
go run ./cmd/receiver -secret whsec_demo

# terminal 2
export WEBHOOK_JWT_SECRET=$(openssl rand -hex 32)   # note it, terminal 3 needs it too
go run ./cmd/engine

# terminal 3: get a token (same WEBHOOK_JWT_SECRET as the engine)...
export WEBHOOK_JWT_SECRET=<same value>
AUTH="Authorization: Bearer $(go run ./cmd/token -sub me -ttl 8h)"

# ...register the receiver as an endpoint...
curl -s -H "$AUTH" -X POST localhost:4000/v1/endpoints -d '{
  "url": "http://localhost:4001/webhooks",
  "secret": "whsec_demo",
  "event_types": ["invoice.paid"]
}'

# ...and publish an event
curl -s -H "$AUTH" -X POST localhost:4000/v1/events -d '{
  "type": "invoice.paid",
  "payload": {"invoice_id": "inv_1", "amount": 4200}
}'
```

Terminal 1 shows the webhook with `signature_verified=true`.

Receiver flags: `-addr` (default `:4001`), `-secret` (verify signatures and
answer 401 when they don't match), `-status` (status code to answer with), and
`-fail-first N` (answer 500 to the first N requests, which is handy to watch
retries).

---

## 5. API reference

All bodies are JSON. Responses wrap data in a named key (`{"endpoint": {...}}`)
and errors look like `{"error": "message"}`.

### Authentication

Every route except `GET /v1/healthcheck` requires a JWT bearer token:

```
Authorization: Bearer eyJhbGciOiJIUzI1NiIs…
```

Tokens are signed with HS256 using `WEBHOOK_JWT_SECRET`
([golang-jwt/jwt v5](https://github.com/golang-jwt/jwt)). A token is accepted
only if:

- it is signed with HS256 (any other algorithm, including `none`, is refused),
- it has an `exp` claim that has not passed (30 s of clock skew is tolerated),
- `iss` is `webhook-engine` and `aud` contains `webhook-engine-api`
  (configurable with `-jwt-issuer` / `-jwt-audience`),
- it has a `sub` claim naming the caller. It is written to the engine logs
  (`subject=…`) on every change, as a simple audit trail.

Issue tokens with the bundled tool, or with any JWT library that produces the
same claims:

```bash
WEBHOOK_JWT_SECRET=… go run ./cmd/token -sub billing-service -ttl 24h
```

Any token signed with the secret can call every route: there are no scopes or
roles yet. Rotating `WEBHOOK_JWT_SECRET` (and restarting) invalidates every
token issued so far.

| Status | Meaning                                                            |
|--------|--------------------------------------------------------------------|
| 400    | malformed JSON, unknown field, bad query parameter                 |
| 401    | missing, malformed, expired or wrongly signed bearer token         |
| 404    | resource not found                                                 |
| 405    | wrong method for the route                                         |
| 409    | duplicate event id, or retrying a delivery that has not failed     |
| 422    | well-formed JSON that breaks a rule (bad URL, missing type, ...)   |

### Health

`GET /v1/healthcheck` returns `{"status":"available"}`, or `"degraded"` when
Postgres does not answer.

### Endpoints

**Create:** `POST /v1/endpoints`

```json
{
  "url": "https://customer.example/webhooks",
  "event_types": ["invoice.paid", "invoice.failed"],
  "secret": "whsec_optional",
  "max_attempts": 8,
  "active": true
}
```

Only `url` is required (it must be `http` or `https`). An empty or missing
`event_types` subscribes to **every** event type. When `secret` is omitted, one
is generated.

Response `201 Created`, with a `Location` header:

```json
{"endpoint": {"id": "ep_…", "url": "…", "event_types": […], "active": true,
              "max_attempts": 8, "created_at": "…", "secret": "whsec_…"}}
```

> ⚠️ The secret is returned **only in this response**. Store it: the endpoint
> owner needs it to verify signatures.

**List:** `GET /v1/endpoints`
**Get:** `GET /v1/endpoints/:id`

**Update:** `PATCH /v1/endpoints/:id`. Send only the fields you want to change:

```json
{"active": false}
{"url": "https://new.example/hook", "event_types": [], "max_attempts": 5}
```

Endpoints are never deleted, because their delivery history references them.
Disable one with `"active": false`. Pending deliveries to a disabled endpoint
are abandoned (marked `failed`, error `endpoint is inactive`) instead of sent.

### Events

**Publish:** `POST /v1/events`

```json
{
  "id": "order-42-paid",
  "type": "invoice.paid",
  "payload": {"any": "json value"}
}
```

`type` and `payload` are required. `id` is optional. If you send one, it acts
as an **idempotency key**: publishing the same id again returns `409` and
creates nothing, so you can safely retry a publish after a timeout.

Response `202 Accepted`: the event, plus one `pending` delivery per active,
subscribed endpoint. These are sent in the background.

**Get:** `GET /v1/events/:id`
**Its deliveries:** `GET /v1/events/:id/deliveries`

### Deliveries

**List:** `GET /v1/deliveries?status=failed&endpoint_id=ep_…&event_id=…&limit=100`
(all filters optional; newest first; `limit` defaults to 100, max 1000)

**Get:** `GET /v1/deliveries/:id`

```json
{"delivery": {
  "id": "dlv_…", "event_id": "…", "endpoint_id": "ep_…",
  "status": "pending",
  "attempt": 1, "max_attempts": 8,
  "next_attempt_at": "…",
  "last_status_code": 500, "last_error": "endpoint responded with status 500",
  "created_at": "…", "updated_at": "…"
}}
```

`status` is one of `pending` (waiting for its next attempt), `in_flight` (being
sent right now), `succeeded`, or `failed` (gave up).

**Retry a failed delivery:** `POST /v1/deliveries/:id/retry`. This gives a
`failed` delivery a fresh set of attempts, starting now. Use it once the
customer has fixed their endpoint. It returns `409` for any other status.

---

## 6. What the customer endpoint receives

```
POST /webhooks HTTP/1.1
Content-Type: application/json
User-Agent: Webhook-engine/1.0
X-Webhook-Event-Id: order-42-paid
X-Webhook-Event-Type: invoice.paid
X-Webhook-Delivery-Id: dlv_…
X-Webhook-Attempt: 1
X-Webhook-Signature: t=1767225600,v1=5257a869e7ec…

{"id":"order-42-paid","type":"invoice.paid","payload":{…},"created_at":"…"}
```

- Any **2xx** answer counts as success. Anything else, including a timeout, a
  connection error or a 3xx (redirects are not followed), is a failed attempt
  and is retried.
- Deliveries are **at least once**. The same event may arrive twice, for
  example after a crash mid-attempt, so receivers should de-duplicate on
  `X-Webhook-Event-Id`.

### Verifying the signature

`v1` is `hex(HMAC-SHA256(secret, "<t>.<raw request body>"))`. To verify it:

1. Split the header on `,` to get `t` and `v1`.
2. Recompute the HMAC over `t + "." + raw body`. Use the raw bytes, not
   re-encoded JSON.
3. Compare in constant time, and reject if `t` is too old (5 minutes is
   typical) to stop replays.

In Go, use the package directly:

```go
err := webhooks.Verify(secret, r.Header.Get(webhooks.SignatureHeader), body, 5*time.Minute, time.Now())
```

Any other language works the same way. For example, in Python:

```python
import hmac, hashlib, time
parts = dict(p.split("=", 1) for p in header.split(","))
expected = hmac.new(secret.encode(), f"{parts['t']}.".encode() + body, hashlib.sha256).hexdigest()
ok = hmac.compare_digest(expected, parts["v1"]) and abs(time.time() - int(parts["t"])) < 300
```

---

## 7. Project layout

```
cmd/engine/          HTTP API + process wiring (main.go, routes.go, handlers)
cmd/receiver/        fake customer endpoint for local testing
cmd/token/           issues API bearer tokens
internal/auth/       JWT issuing and verification (golang-jwt/jwt v5)
internal/webhooks/   domain: types, validation, retry policy, signing, ids
internal/stores/     persistence: Store interface, Postgres and in-memory
internal/dispatcher/ background worker that sends deliveries
migrations/          SQL schema
docs/                architecture and testing guides
```
