package db

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

type Webhook struct {
	ID          string    `json:"id"`
	AccountID   string    `json:"account_id"`
	NumberID    *string   `json:"number_id"`
	AllAccounts bool      `json:"all_accounts"`
	URL         string    `json:"url"`
	Secret      string    `json:"secret,omitempty"`
	Events      []string  `json:"events"`
	Active      bool      `json:"active"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

const webhookCols = `id, account_id, number_id, all_accounts, url, secret, events, active, description, created_at`

func scanWebhook(r pgx.Row) (*Webhook, error) {
	w := &Webhook{}
	err := r.Scan(&w.ID, &w.AccountID, &w.NumberID, &w.AllAccounts, &w.URL, &w.Secret, &w.Events, &w.Active, &w.Description, &w.CreatedAt)
	return w, notFound(err)
}

func (d *DB) CreateWebhook(ctx context.Context, w *Webhook) error {
	return d.Pool.QueryRow(ctx, `INSERT INTO wai_webhooks (id, account_id, number_id, all_accounts, url, secret, events, active, description)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING created_at`,
		w.ID, w.AccountID, w.NumberID, w.AllAccounts, w.URL, w.Secret, w.Events, w.Active, w.Description).Scan(&w.CreatedAt)
}

func (d *DB) GetWebhook(ctx context.Context, id string) (*Webhook, error) {
	return scanWebhook(d.Pool.QueryRow(ctx, `SELECT `+webhookCols+` FROM wai_webhooks WHERE id=$1`, id))
}

func (d *DB) ListWebhooks(ctx context.Context, accountID string) ([]*Webhook, error) {
	rows, err := d.Pool.Query(ctx, `SELECT `+webhookCols+` FROM wai_webhooks WHERE account_id=$1 ORDER BY created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Webhook{}
	for rows.Next() {
		w, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (d *DB) UpdateWebhook(ctx context.Context, w *Webhook) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_webhooks SET url=$2, events=$3, active=$4, description=$5, number_id=$6, secret=$7 WHERE id=$1`,
		w.ID, w.URL, w.Events, w.Active, w.Description, w.NumberID, w.Secret)
	return err
}

func (d *DB) DeleteWebhook(ctx context.Context, id string) error {
	_, err := d.Pool.Exec(ctx, `DELETE FROM wai_webhooks WHERE id=$1`, id)
	return err
}

// ---- Events ----

type Event struct {
	ID        string          `json:"id"`
	Seq       int64           `json:"seq"`
	AccountID string          `json:"account_id"`
	NumberID  *string         `json:"number_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

func (d *DB) NextEventSeq(ctx context.Context) (int64, error) {
	var seq int64
	err := d.Pool.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('wai_events','seq'))`).Scan(&seq)
	return seq, err
}

// InsertEvent stores an event and queues a delivery for each matching webhook (or only onlyWebhook if set).
func (d *DB) InsertEvent(ctx context.Context, e *Event, onlyWebhook string) (int, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO wai_events (id, seq, account_id, number_id, type, payload, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		e.ID, e.Seq, e.AccountID, e.NumberID, e.Type, []byte(e.Payload), e.CreatedAt); err != nil {
		return 0, err
	}
	var tag interface{ RowsAffected() int64 }
	if onlyWebhook != "" {
		tag, err = tx.Exec(ctx, `INSERT INTO wai_deliveries (id, webhook_id, event_id)
			VALUES ('dlv_' || substr(md5(random()::text || clock_timestamp()::text), 1, 20), $1, $2)`, onlyWebhook, e.ID)
	} else {
		tag, err = tx.Exec(ctx, `INSERT INTO wai_deliveries (id, webhook_id, event_id)
			SELECT 'dlv_' || substr(md5(random()::text || clock_timestamp()::text || w.id), 1, 20), w.id, $1
			FROM wai_webhooks w
			WHERE w.active
			  AND (w.account_id = $2 OR w.all_accounts)
			  AND (w.number_id IS NULL OR w.number_id = $3)
			  AND ($4 = ANY(w.events) OR '*' = ANY(w.events) OR (split_part($4, '.', 1) || '.*') = ANY(w.events))`,
			e.ID, e.AccountID, e.NumberID, e.Type)
	}
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), tx.Commit(ctx)
}

type EventFilter struct {
	AccountID   string
	AllAccounts bool
	NumberIDs   []string // nil = any
	After       int64
	Types       []string
	Limit       int
}

func (d *DB) ListEvents(ctx context.Context, f EventFilter) ([]*Event, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	rows, err := d.Pool.Query(ctx, `SELECT id, seq, account_id, number_id, type, payload, created_at FROM wai_events
		WHERE ($1 OR account_id=$2) AND seq > $3
		  AND ($4::text[] IS NULL OR number_id = ANY($4))
		  AND ($5::text[] IS NULL OR type = ANY($5) OR (split_part(type, '.', 1) || '.*') = ANY($5))
		ORDER BY seq LIMIT $6`, f.AllAccounts, f.AccountID, f.After, f.NumberIDs, nilIfEmpty(f.Types), f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Event{}
	for rows.Next() {
		e := &Event{}
		var payload []byte
		if err := rows.Scan(&e.ID, &e.Seq, &e.AccountID, &e.NumberID, &e.Type, &payload, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Payload = payload
		out = append(out, e)
	}
	return out, rows.Err()
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

func (d *DB) PruneEvents(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := d.Pool.Exec(ctx, `DELETE FROM wai_events WHERE created_at < $1`, time.Now().Add(-olderThan))
	return tag.RowsAffected(), err
}

// ---- Deliveries ----

type Delivery struct {
	ID            string     `json:"id"`
	WebhookID     string     `json:"webhook_id"`
	EventID       string     `json:"event_id"`
	EventType     string     `json:"event_type"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt time.Time  `json:"next_attempt_at"`
	LastStatus    *int       `json:"last_status"`
	LastError     *string    `json:"last_error"`
	CreatedAt     time.Time  `json:"created_at"`
	DeliveredAt   *time.Time `json:"delivered_at"`
}

type DueDelivery struct {
	ID       string
	Attempts int
	URL      string
	Secret   string
	EventID  string
	Type     string
	Payload  []byte
}

// ClaimDueDeliveries leases due deliveries for 2 minutes so a crash does not lose them.
func (d *DB) ClaimDueDeliveries(ctx context.Context, limit int) ([]*DueDelivery, error) {
	rows, err := d.Pool.Query(ctx, `WITH due AS (
			SELECT id FROM wai_deliveries WHERE status='pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at LIMIT $1 FOR UPDATE SKIP LOCKED
		), claimed AS (
			UPDATE wai_deliveries dl SET next_attempt_at = now() + interval '2 minutes', updated_at = now()
			FROM due WHERE dl.id = due.id RETURNING dl.id, dl.attempts, dl.webhook_id, dl.event_id
		)
		SELECT c.id, c.attempts, w.url, w.secret, e.id, e.type, e.payload
		FROM claimed c JOIN wai_webhooks w ON w.id = c.webhook_id JOIN wai_events e ON e.id = c.event_id
		ORDER BY e.seq`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*DueDelivery{}
	for rows.Next() {
		dd := &DueDelivery{}
		if err := rows.Scan(&dd.ID, &dd.Attempts, &dd.URL, &dd.Secret, &dd.EventID, &dd.Type, &dd.Payload); err != nil {
			return nil, err
		}
		out = append(out, dd)
	}
	return out, rows.Err()
}

func (d *DB) FinishDelivery(ctx context.Context, id string, ok bool, httpStatus int, errMsg string, next *time.Time) error {
	var statusPtr *int
	if httpStatus > 0 {
		statusPtr = &httpStatus
	}
	var errPtr *string
	if errMsg != "" {
		errPtr = &errMsg
	}
	status := "pending"
	if ok {
		status = "success"
	} else if next == nil {
		status = "failed"
	}
	nextAt := time.Now()
	if next != nil {
		nextAt = *next
	}
	_, err := d.Pool.Exec(ctx, `UPDATE wai_deliveries SET status=$2, attempts=attempts+1, last_status=$3, last_error=$4, next_attempt_at=$5, updated_at=now(),
		delivered_at = CASE WHEN $2='success' THEN now() ELSE delivered_at END WHERE id=$1`, id, status, statusPtr, errPtr, nextAt)
	return err
}

func (d *DB) ListDeliveries(ctx context.Context, webhookID string, limit int) ([]*Delivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.Pool.Query(ctx, `SELECT dl.id, dl.webhook_id, dl.event_id, e.type, dl.status, dl.attempts, dl.next_attempt_at, dl.last_status, dl.last_error, dl.created_at, dl.delivered_at
		FROM wai_deliveries dl JOIN wai_events e ON e.id = dl.event_id WHERE dl.webhook_id=$1 ORDER BY dl.created_at DESC LIMIT $2`, webhookID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Delivery{}
	for rows.Next() {
		x := &Delivery{}
		if err := rows.Scan(&x.ID, &x.WebhookID, &x.EventID, &x.EventType, &x.Status, &x.Attempts, &x.NextAttemptAt, &x.LastStatus, &x.LastError, &x.CreatedAt, &x.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// RetryDelivery re-queues a delivery belonging to the given webhook.
func (d *DB) RetryDelivery(ctx context.Context, webhookID, id string) error {
	tag, err := d.Pool.Exec(ctx, `UPDATE wai_deliveries SET status='pending', next_attempt_at=now(), updated_at=now() WHERE id=$1 AND webhook_id=$2`, id, webhookID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
