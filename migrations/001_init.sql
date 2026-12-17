-- Schema of the webhook engine. It mirrors the tables already created in the
-- webhookdb database and is safe to run more than once.
--
-- docker-compose mounts this folder into /docker-entrypoint-initdb.d, so a
-- brand-new Postgres volume is initialised automatically. On an existing
-- volume, apply it by hand:
--   docker exec -i postgres_dev psql -U admin -d webhookdb < migrations/001_init.sql

CREATE TABLE IF NOT EXISTS events (
    id         text        PRIMARY KEY,
    type       text        NOT NULL,
    payload    jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS endpoints (
    id           text        PRIMARY KEY,
    url          text        NOT NULL,
    secret       text        NOT NULL,
    event_types  text[]      NOT NULL DEFAULT '{}'::text[],
    active       boolean     NOT NULL DEFAULT true,
    max_attempts integer     NOT NULL DEFAULT 8,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS deliveries (
    id               text        PRIMARY KEY,
    event_id         text        NOT NULL REFERENCES events (id),
    endpoint_id      text        NOT NULL REFERENCES endpoints (id),
    status           text        NOT NULL,
    attempt          integer     NOT NULL DEFAULT 0,
    max_attempts     integer     NOT NULL,
    next_attempt_at  timestamptz NOT NULL,
    last_status_code integer,
    last_error       text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    completed_at     timestamptz,
    UNIQUE (event_id, endpoint_id)
);

-- The dispatcher's hot query: "pending deliveries due now, oldest first".
CREATE INDEX IF NOT EXISTS deliveries_due_idx
    ON deliveries (next_attempt_at)
    WHERE status = 'pending';
