package db

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type Account struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Email     *string   `json:"email,omitempty"`
	Kind      string    `json:"kind"`
	IsAdmin   bool      `json:"is_admin"`
	Origin    string    `json:"-"` // invite | open (self-service signup)
	CreatedAt time.Time `json:"created_at"`
}

const accountCols = `id, name, email, kind, is_admin, origin, created_at`

func scanAccount(r pgx.Row) (*Account, error) {
	a := &Account{}
	err := r.Scan(&a.ID, &a.Name, &a.Email, &a.Kind, &a.IsAdmin, &a.Origin, &a.CreatedAt)
	return a, notFound(err)
}

func (d *DB) CreateAccount(ctx context.Context, a *Account) error {
	return createAccount(ctx, d.Pool, a)
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func createAccount(ctx context.Context, q querier, a *Account) error {
	if a.Origin == "" {
		a.Origin = "invite"
	}
	return q.QueryRow(ctx,
		`INSERT INTO wai_accounts (id, name, email, kind, is_admin, origin) VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at`,
		a.ID, a.Name, a.Email, a.Kind, a.IsAdmin, a.Origin).Scan(&a.CreatedAt)
}

func (d *DB) GetAccount(ctx context.Context, id string) (*Account, error) {
	return scanAccount(d.Pool.QueryRow(ctx, `SELECT `+accountCols+` FROM wai_accounts WHERE id=$1`, id))
}

func (d *DB) ListAccounts(ctx context.Context) ([]*Account, error) {
	rows, err := d.Pool.Query(ctx, `SELECT `+accountCols+` FROM wai_accounts ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Account{}
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (d *DB) UpdateAccountName(ctx context.Context, id, name string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_accounts SET name=$2 WHERE id=$1`, id, name)
	return err
}

func (d *DB) DeleteAccount(ctx context.Context, id string) error {
	_, err := d.Pool.Exec(ctx, `DELETE FROM wai_accounts WHERE id=$1`, id)
	return err
}

// EnsureAdmin creates (or refreshes) the bootstrap admin account and its key.
func (d *DB) EnsureAdmin(ctx context.Context, keyHash, keyPrefix string) error {
	_, err := d.Pool.Exec(ctx, `INSERT INTO wai_accounts (id, name, kind, is_admin) VALUES ('acc_admin','Admin','human',TRUE)
		ON CONFLICT (id) DO UPDATE SET is_admin=TRUE`)
	if err != nil {
		return err
	}
	_, err = d.Pool.Exec(ctx, `INSERT INTO wai_api_keys (id, account_id, name, prefix, hash, scopes)
		VALUES ('key_admin','acc_admin','Bootstrap admin key (WAI_ADMIN_KEY)',$2,$1,ARRAY['read','send','manage'])
		ON CONFLICT (id) DO UPDATE SET hash=$1, prefix=$2, revoked_at=NULL`, keyHash, keyPrefix)
	return err
}

// ---- API keys ----

type APIKey struct {
	ID         string     `json:"id"`
	AccountID  string     `json:"account_id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes"`
	NumberIDs  []string   `json:"number_ids"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	IsSession  bool       `json:"is_session,omitempty"` // created by a dashboard sign-in
}

const keyCols = `id, account_id, name, prefix, scopes, number_ids, created_at, last_used_at, revoked_at, expires_at, is_session`

func scanKey(r pgx.Row) (*APIKey, error) {
	k := &APIKey{}
	err := r.Scan(&k.ID, &k.AccountID, &k.Name, &k.Prefix, &k.Scopes, &k.NumberIDs, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.ExpiresAt, &k.IsSession)
	return k, notFound(err)
}

func (d *DB) CreateAPIKey(ctx context.Context, k *APIKey, hash string) error {
	return d.Pool.QueryRow(ctx, `INSERT INTO wai_api_keys (id, account_id, name, prefix, hash, scopes, number_ids, expires_at, is_session)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING created_at`,
		k.ID, k.AccountID, k.Name, k.Prefix, hash, k.Scopes, k.NumberIDs, k.ExpiresAt, k.IsSession).Scan(&k.CreatedAt)
}

// GetAPIKeyByHash returns an active key and its account.
func (d *DB) GetAPIKeyByHash(ctx context.Context, hash string) (*APIKey, *Account, error) {
	row := d.Pool.QueryRow(ctx, `SELECT k.id, k.account_id, k.name, k.prefix, k.scopes, k.number_ids, k.created_at, k.last_used_at, k.revoked_at, k.expires_at, k.is_session,
		a.id, a.name, a.email, a.kind, a.is_admin, a.origin, a.created_at
		FROM wai_api_keys k JOIN wai_accounts a ON a.id = k.account_id
		WHERE k.hash=$1 AND k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at > now())`, hash)
	k, a := &APIKey{}, &Account{}
	err := row.Scan(&k.ID, &k.AccountID, &k.Name, &k.Prefix, &k.Scopes, &k.NumberIDs, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.ExpiresAt, &k.IsSession,
		&a.ID, &a.Name, &a.Email, &a.Kind, &a.IsAdmin, &a.Origin, &a.CreatedAt)
	if err != nil {
		return nil, nil, notFound(err)
	}
	return k, a, nil
}

func (d *DB) TouchAPIKey(ctx context.Context, id string) {
	_, _ = d.Pool.Exec(ctx, `UPDATE wai_api_keys SET last_used_at=now() WHERE id=$1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, id)
}

func (d *DB) ListAPIKeys(ctx context.Context, accountID string) ([]*APIKey, error) {
	rows, err := d.Pool.Query(ctx, `SELECT `+keyCols+` FROM wai_api_keys WHERE account_id=$1 AND (expires_at IS NULL OR expires_at > now()) ORDER BY created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*APIKey{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (d *DB) RevokeAPIKey(ctx context.Context, accountID, id string) error {
	tag, err := d.Pool.Exec(ctx, `UPDATE wai_api_keys SET revoked_at=now() WHERE id=$1 AND account_id=$2 AND revoked_at IS NULL`, id, accountID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- Invites ----

type Invite struct {
	ID        string     `json:"id"`
	Note      string     `json:"note"`
	MaxUses   int        `json:"max_uses"`
	Uses      int        `json:"uses"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

func (d *DB) CreateInvite(ctx context.Context, inv *Invite, hash, createdBy string) error {
	return d.Pool.QueryRow(ctx, `INSERT INTO wai_invites (id, hash, note, max_uses, expires_at, created_by) VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at`,
		inv.ID, hash, inv.Note, inv.MaxUses, inv.ExpiresAt, createdBy).Scan(&inv.CreatedAt)
}

func (d *DB) ListInvites(ctx context.Context) ([]*Invite, error) {
	rows, err := d.Pool.Query(ctx, `SELECT id, note, max_uses, uses, expires_at, created_at FROM wai_invites ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Invite{}
	for rows.Next() {
		i := &Invite{}
		if err := rows.Scan(&i.ID, &i.Note, &i.MaxUses, &i.Uses, &i.ExpiresAt, &i.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (d *DB) DeleteInvite(ctx context.Context, id string) error {
	_, err := d.Pool.Exec(ctx, `DELETE FROM wai_invites WHERE id=$1`, id)
	return err
}

// ConsumeInvite atomically uses one slot of a valid invite. Returns ErrNotFound if invalid.
func (d *DB) ConsumeInvite(ctx context.Context, hash string) error {
	tag, err := d.Pool.Exec(ctx, `UPDATE wai_invites SET uses = uses + 1
		WHERE hash=$1 AND uses < max_uses AND (expires_at IS NULL OR expires_at > now())`, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
