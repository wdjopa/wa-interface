package db

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type Number struct {
	ID                 string     `json:"id"`
	AccountID          string     `json:"account_id"`
	Label              string     `json:"label"`
	DeviceJID          *string    `json:"-"`
	Phone              *string    `json:"phone"`
	PushName           *string    `json:"push_name,omitempty"`
	Status             string     `json:"status"`
	StatusDetail       *string    `json:"status_detail,omitempty"`
	PairTokenExpiresAt *time.Time `json:"-"`
	RatePerMinute      int        `json:"rate_per_minute"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	ConnectedAt        *time.Time `json:"connected_at,omitempty"`
}

const numberCols = `id, account_id, label, device_jid, phone, push_name, status, status_detail, pair_token_expires_at, rate_per_minute, created_at, updated_at, connected_at`

func scanNumber(r pgx.Row) (*Number, error) {
	n := &Number{}
	err := r.Scan(&n.ID, &n.AccountID, &n.Label, &n.DeviceJID, &n.Phone, &n.PushName, &n.Status, &n.StatusDetail,
		&n.PairTokenExpiresAt, &n.RatePerMinute, &n.CreatedAt, &n.UpdatedAt, &n.ConnectedAt)
	return n, notFound(err)
}

func (d *DB) listNumbers(ctx context.Context, q string, args ...any) ([]*Number, error) {
	rows, err := d.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Number{}
	for rows.Next() {
		n, err := scanNumber(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (d *DB) CreateNumber(ctx context.Context, n *Number) error {
	return d.Pool.QueryRow(ctx, `INSERT INTO wai_numbers (id, account_id, label, rate_per_minute) VALUES ($1,$2,$3,$4) RETURNING status, created_at, updated_at`,
		n.ID, n.AccountID, n.Label, n.RatePerMinute).Scan(&n.Status, &n.CreatedAt, &n.UpdatedAt)
}

func (d *DB) GetNumber(ctx context.Context, id string) (*Number, error) {
	return scanNumber(d.Pool.QueryRow(ctx, `SELECT `+numberCols+` FROM wai_numbers WHERE id=$1`, id))
}

func (d *DB) GetNumberByPairToken(ctx context.Context, hash string) (*Number, error) {
	return scanNumber(d.Pool.QueryRow(ctx, `SELECT `+numberCols+` FROM wai_numbers WHERE pair_token_hash=$1 AND pair_token_expires_at > now()`, hash))
}

func (d *DB) ListNumbers(ctx context.Context, accountID string) ([]*Number, error) {
	return d.listNumbers(ctx, `SELECT `+numberCols+` FROM wai_numbers WHERE account_id=$1 ORDER BY created_at`, accountID)
}

func (d *DB) ListAllNumbers(ctx context.Context) ([]*Number, error) {
	return d.listNumbers(ctx, `SELECT `+numberCols+` FROM wai_numbers ORDER BY created_at`)
}

func (d *DB) ListPairedNumbers(ctx context.Context) ([]*Number, error) {
	return d.listNumbers(ctx, `SELECT `+numberCols+` FROM wai_numbers WHERE device_jid IS NOT NULL ORDER BY created_at`)
}

func (d *DB) UpdateNumberSettings(ctx context.Context, id string, label *string, rate *int) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_numbers SET label=COALESCE($2,label), rate_per_minute=COALESCE($3,rate_per_minute), updated_at=now() WHERE id=$1`, id, label, rate)
	return err
}

// SetNumberStatus updates the status and reports whether it actually changed.
func (d *DB) SetNumberStatus(ctx context.Context, id, status string, detail *string) (bool, error) {
	tag, err := d.Pool.Exec(ctx, `UPDATE wai_numbers SET status=$2, status_detail=$3, updated_at=now(),
		connected_at = CASE WHEN $2='connected' AND status<>'connected' THEN now() ELSE connected_at END
		WHERE id=$1 AND (status IS DISTINCT FROM $2 OR status_detail IS DISTINCT FROM $3)`, id, status, detail)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (d *DB) SetNumberPushName(ctx context.Context, id, pushName string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_numbers SET push_name=NULLIF($2,'') WHERE id=$1`, id, pushName)
	return err
}

// SetNumberPaired stores the device JID after a successful pairing, unlinking any older record of the same device.
func (d *DB) SetNumberPaired(ctx context.Context, id, deviceJID, phone string) error {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE wai_numbers SET device_jid=NULL, status='logged_out', status_detail='paired again on another number record', updated_at=now() WHERE device_jid=$1 AND id<>$2`, deviceJID, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE wai_numbers SET device_jid=$2, phone=$3, pair_token_expires_at=LEAST(pair_token_expires_at, now() + interval '5 minutes'), updated_at=now() WHERE id=$1`, id, deviceJID, phone); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (d *DB) ClearNumberDevice(ctx context.Context, id string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_numbers SET device_jid=NULL, updated_at=now() WHERE id=$1`, id)
	return err
}

func (d *DB) SetPairToken(ctx context.Context, id, hash string, expires time.Time) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_numbers SET pair_token_hash=$2, pair_token_expires_at=$3 WHERE id=$1`, id, hash, expires)
	return err
}

func (d *DB) DeleteNumber(ctx context.Context, id string) error {
	_, err := d.Pool.Exec(ctx, `DELETE FROM wai_numbers WHERE id=$1`, id)
	return err
}
