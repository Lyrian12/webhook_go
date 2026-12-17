package stores

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"Webhook-engine/internal/webhooks"
)

// Postgres is the production Store, backed by the schema in
// migrations/001_init.sql.
type Postgres struct {
	db *sql.DB
}

var _ Store = (*Postgres)(nil)

func NewPostgres(db *sql.DB) *Postgres {
	return &Postgres{db: db}
}

// uniqueViolation is the Postgres error code for a unique constraint failure.
const uniqueViolation = "23505"

// foreignKeyViolation is the Postgres error code for a missing referenced row.
const foreignKeyViolation = "23503"

func translateError(err error) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		switch pqErr.Code {
		case uniqueViolation:
			return fmt.Errorf("%w: %s", ErrDuplicate, pqErr.Constraint)
		case foreignKeyViolation:
			return fmt.Errorf("%w: %s", ErrNotFound, pqErr.Constraint)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// --- endpoints ---------------------------------------------------------------

const endpointColumns = `id, url, secret, event_types, active, max_attempts, created_at`

func (p *Postgres) CreateEndpoint(ctx context.Context, ep webhooks.Endpoint) error {
	const q = `INSERT INTO endpoints (` + endpointColumns + `) VALUES ($1, $2, $3, $4, $5, $6, $7)`

	_, err := p.db.ExecContext(ctx, q,
		ep.ID, ep.URL, ep.Secret, pq.Array(nonNil(ep.EventTypes)), ep.Active, ep.MaxAttempts, ep.CreatedAt)
	return translateError(err)
}

func (p *Postgres) GetEndpoint(ctx context.Context, id string) (webhooks.Endpoint, error) {
	const q = `SELECT ` + endpointColumns + ` FROM endpoints WHERE id = $1`

	ep, err := scanEndpoint(p.db.QueryRowContext(ctx, q, id))
	return ep, translateError(err)
}

func (p *Postgres) ListEndpoints(ctx context.Context) ([]webhooks.Endpoint, error) {
	const q = `SELECT ` + endpointColumns + ` FROM endpoints ORDER BY created_at, id`

	rows, err := p.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]webhooks.Endpoint, 0)
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

func (p *Postgres) UpdateEndpoint(ctx context.Context, ep webhooks.Endpoint) error {
	const q = `
		UPDATE endpoints
		SET url = $2, secret = $3, event_types = $4, active = $5, max_attempts = $6
		WHERE id = $1`

	res, err := p.db.ExecContext(ctx, q,
		ep.ID, ep.URL, ep.Secret, pq.Array(nonNil(ep.EventTypes)), ep.Active, ep.MaxAttempts)
	if err != nil {
		return translateError(err)
	}
	return expectOneRow(res)
}

func scanEndpoint(row rowScanner) (webhooks.Endpoint, error) {
	var ep webhooks.Endpoint
	err := row.Scan(&ep.ID, &ep.URL, &ep.Secret, pq.Array(&ep.EventTypes), &ep.Active, &ep.MaxAttempts, &ep.CreatedAt)
	ep.EventTypes = nonNil(ep.EventTypes)
	return ep, err
}

// --- events ------------------------------------------------------------------

func (p *Postgres) CreateEvent(ctx context.Context, event webhooks.Event, deliveries []webhooks.Delivery) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// Rollback after a successful Commit is a no-op.
	defer func() { _ = tx.Rollback() }()

	// jsonb must be sent as text: lib/pq would encode []byte as bytea.
	const insertEvent = `INSERT INTO events (id, type, payload, created_at) VALUES ($1, $2, $3, $4)`
	if _, err := tx.ExecContext(ctx, insertEvent, event.ID, event.Type, string(event.Payload), event.CreatedAt); err != nil {
		return translateError(err)
	}

	const insertDelivery = `INSERT INTO deliveries (` + deliveryColumns + `)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`
	for _, d := range deliveries {
		if _, err := tx.ExecContext(ctx, insertDelivery, deliveryArgs(d)...); err != nil {
			return translateError(err)
		}
	}

	return tx.Commit()
}

func (p *Postgres) GetEvent(ctx context.Context, id string) (webhooks.Event, error) {
	const q = `SELECT id, type, payload, created_at FROM events WHERE id = $1`

	var e webhooks.Event
	var payload []byte
	err := p.db.QueryRowContext(ctx, q, id).Scan(&e.ID, &e.Type, &payload, &e.CreatedAt)
	e.Payload = payload
	return e, translateError(err)
}

// --- deliveries --------------------------------------------------------------

const deliveryColumns = `id, event_id, endpoint_id, status, attempt, max_attempts, next_attempt_at,
	last_status_code, last_error, created_at, updated_at, completed_at`

func (p *Postgres) GetDelivery(ctx context.Context, id string) (webhooks.Delivery, error) {
	const q = `SELECT ` + deliveryColumns + ` FROM deliveries WHERE id = $1`

	d, err := scanDelivery(p.db.QueryRowContext(ctx, q, id))
	return d, translateError(err)
}

func (p *Postgres) ListDeliveries(ctx context.Context, f DeliveryFilter) ([]webhooks.Delivery, error) {
	const q = `
		SELECT ` + deliveryColumns + `
		FROM deliveries
		WHERE ($1 = '' OR event_id = $1)
		  AND ($2 = '' OR endpoint_id = $2)
		  AND ($3 = '' OR status = $3)
		ORDER BY created_at DESC, id
		LIMIT $4`

	rows, err := p.db.QueryContext(ctx, q, f.EventID, f.EndpointID, string(f.Status), normalizeLimit(f.Limit))
	if err != nil {
		return nil, err
	}
	return collectDeliveries(rows)
}

func (p *Postgres) UpdateDelivery(ctx context.Context, d webhooks.Delivery) error {
	const q = `
		UPDATE deliveries
		SET status = $2, attempt = $3, max_attempts = $4, next_attempt_at = $5,
		    last_status_code = $6, last_error = $7, updated_at = $8, completed_at = $9
		WHERE id = $1`

	res, err := p.db.ExecContext(ctx, q,
		d.ID, string(d.Status), d.Attempt, d.MaxAttempts, d.NextAttemptAt,
		nullInt(d.LastStatusCode), nullString(d.LastError), d.UpdatedAt, d.CompletedAt)
	if err != nil {
		return translateError(err)
	}
	return expectOneRow(res)
}

// ClaimDueDeliveries uses FOR UPDATE SKIP LOCKED so several engine instances
// can poll the same table without ever claiming the same row twice.
func (p *Postgres) ClaimDueDeliveries(ctx context.Context, now time.Time, limit int) ([]webhooks.Delivery, error) {
	const q = `
		UPDATE deliveries
		SET status = 'in_flight', updated_at = $1
		WHERE id IN (
			SELECT id
			FROM deliveries
			WHERE status = 'pending' AND next_attempt_at <= $1
			ORDER BY next_attempt_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		RETURNING ` + deliveryColumns

	rows, err := p.db.QueryContext(ctx, q, now, limit)
	if err != nil {
		return nil, err
	}
	return collectDeliveries(rows)
}

func (p *Postgres) RequeueStale(ctx context.Context, cutoff, now time.Time) (int, error) {
	const q = `
		UPDATE deliveries
		SET status = 'pending', updated_at = $2
		WHERE status = 'in_flight' AND updated_at < $1`

	res, err := p.db.ExecContext(ctx, q, cutoff, now)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func deliveryArgs(d webhooks.Delivery) []any {
	return []any{
		d.ID, d.EventID, d.EndpointID, string(d.Status), d.Attempt, d.MaxAttempts, d.NextAttemptAt,
		nullInt(d.LastStatusCode), nullString(d.LastError), d.CreatedAt, d.UpdatedAt, d.CompletedAt,
	}
}

func scanDelivery(row rowScanner) (webhooks.Delivery, error) {
	var (
		d         webhooks.Delivery
		status    string
		code      sql.NullInt64
		lastError sql.NullString
		completed sql.NullTime
	)
	err := row.Scan(&d.ID, &d.EventID, &d.EndpointID, &status, &d.Attempt, &d.MaxAttempts, &d.NextAttemptAt,
		&code, &lastError, &d.CreatedAt, &d.UpdatedAt, &completed)
	if err != nil {
		return webhooks.Delivery{}, err
	}

	d.Status = webhooks.DeliveryStatus(status)
	d.LastStatusCode = int(code.Int64)
	d.LastError = lastError.String
	if completed.Valid {
		t := completed.Time
		d.CompletedAt = &t
	}
	return d, nil
}

func collectDeliveries(rows *sql.Rows) ([]webhooks.Delivery, error) {
	defer rows.Close()

	out := make([]webhooks.Delivery, 0)
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// --- helpers -----------------------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func expectOneRow(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// nonNil turns a nil slice into an empty one: pq.Array(nil) is sent as NULL,
// which the NOT NULL event_types column rejects.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nullInt(v int) sql.NullInt64 {
	return sql.NullInt64{Int64: int64(v), Valid: v != 0}
}

func nullString(v string) sql.NullString {
	return sql.NullString{String: v, Valid: v != ""}
}
