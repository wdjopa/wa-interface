package db

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrTaken means the identity already belongs to an account.
var ErrTaken = errors.New("identity already used")

// ErrClaimed means the claim link was used by someone else in the meantime.
var ErrClaimed = errors.New("claim link already used")

// Identity is a verified way to sign in to an account.
type Identity struct {
	Provider  string    `json:"provider"` // whatsapp | email | google
	Subject   string    `json:"-"`
	AccountID string    `json:"-"`
	Display   string    `json:"display"`
	CreatedAt time.Time `json:"created_at"`
}

func (d *DB) ListIdentities(ctx context.Context, accountID string) ([]*Identity, error) {
	rows, err := d.Pool.Query(ctx, `SELECT provider, subject, account_id, display, created_at FROM wai_identities WHERE account_id=$1 ORDER BY created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Identity{}
	for rows.Next() {
		i := &Identity{}
		if err := rows.Scan(&i.Provider, &i.Subject, &i.AccountID, &i.Display, &i.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (d *DB) IdentityAccount(ctx context.Context, provider, subject string) (string, error) {
	var id string
	err := d.Pool.QueryRow(ctx, `SELECT account_id FROM wai_identities WHERE provider=$1 AND subject=$2`, provider, subject).Scan(&id)
	return id, notFound(err)
}

// AddIdentities links identities to an account, creating it first when create is set.
// The account's claim link stops working; when claimHash is set it must still be the valid one,
// so that only the first person to use a claim link becomes the owner. Returns ErrTaken if an identity is already linked.
func (d *DB) AddIdentities(ctx context.Context, accountID string, create *Account, claimHash *string, ids ...*Identity) error {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if create != nil {
		if err := createAccount(ctx, tx, create); err != nil {
			return err
		}
	}
	for _, i := range ids {
		if _, err := tx.Exec(ctx, `INSERT INTO wai_identities (provider, subject, account_id, display) VALUES ($1,$2,$3,$4)`,
			i.Provider, i.Subject, accountID, i.Display); err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "23505" {
				return ErrTaken
			}
			return err
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE wai_accounts SET claim_token_hash=NULL, claim_expires_at=NULL WHERE id=$1 AND ($2::text IS NULL OR claim_token_hash=$2)`, accountID, claimHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrClaimed
	}
	return tx.Commit(ctx)
}

func (d *DB) SetClaimToken(ctx context.Context, accountID, hash string, expires time.Time) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_accounts SET claim_token_hash=$2, claim_expires_at=$3 WHERE id=$1`, accountID, hash, expires)
	return err
}

func (d *DB) GetAccountByClaim(ctx context.Context, hash string) (*Account, error) {
	return scanAccount(d.Pool.QueryRow(ctx, `SELECT `+accountCols+` FROM wai_accounts WHERE claim_token_hash=$1 AND claim_expires_at > now()`, hash))
}

// ---- Logins (one sign-in attempt) ----

type Login struct {
	ID            string
	Method        string
	SecretHash    string
	CodeHash      *string
	Subject       *string
	ClaimHash     *string // set when linking through a claim link
	LinkAccountID *string // set when linking an identity to an existing account
	AccountID     *string // set once confirmed
	IsNew         bool
	Error         *string
	ExpiresAt     time.Time
	ConfirmedAt   *time.Time
	ConsumedAt    *time.Time
}

const loginCols = `id, method, secret_hash, code_hash, subject, claim_hash, link_account_id, account_id, is_new, error, expires_at, confirmed_at, consumed_at`

func scanLogin(r pgx.Row) (*Login, error) {
	l := &Login{}
	err := r.Scan(&l.ID, &l.Method, &l.SecretHash, &l.CodeHash, &l.Subject, &l.ClaimHash, &l.LinkAccountID, &l.AccountID, &l.IsNew, &l.Error, &l.ExpiresAt, &l.ConfirmedAt, &l.ConsumedAt)
	return l, notFound(err)
}

func (d *DB) CreateLogin(ctx context.Context, l *Login) error {
	_, err := d.Pool.Exec(ctx, `INSERT INTO wai_logins (id, method, secret_hash, code_hash, subject, claim_hash, link_account_id, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		l.ID, l.Method, l.SecretHash, l.CodeHash, l.Subject, l.ClaimHash, l.LinkAccountID, l.ExpiresAt)
	return err
}

func (d *DB) GetLogin(ctx context.Context, id, secretHash string) (*Login, error) {
	return scanLogin(d.Pool.QueryRow(ctx, `SELECT `+loginCols+` FROM wai_logins WHERE id=$1 AND secret_hash=$2 AND expires_at > now()`, id, secretHash))
}

// TakeLoginByCode claims a pending login by its code, so that each code works once.
func (d *DB) TakeLoginByCode(ctx context.Context, method, codeHash, subject string) (*Login, error) {
	return scanLogin(d.Pool.QueryRow(ctx, `UPDATE wai_logins SET subject=$3, code_hash=NULL
		WHERE method=$1 AND code_hash=$2 AND confirmed_at IS NULL AND expires_at > now() RETURNING `+loginCols, method, codeHash, subject))
}

// TryLoginCode counts one attempt and returns the login, or ErrNotFound when attempts ran out.
func (d *DB) TryLoginCode(ctx context.Context, id, secretHash string, maxAttempts int) (*Login, error) {
	return scanLogin(d.Pool.QueryRow(ctx, `UPDATE wai_logins SET attempts=attempts+1
		WHERE id=$1 AND secret_hash=$2 AND attempts < $3 AND code_hash IS NOT NULL AND confirmed_at IS NULL AND expires_at > now() RETURNING `+loginCols, id, secretHash, maxAttempts))
}

func (d *DB) ConfirmLogin(ctx context.Context, id, accountID string, isNew, createdIdentity bool) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_logins SET account_id=$2, is_new=$3, created_identity=$4, confirmed_at=now(), code_hash=NULL WHERE id=$1 AND confirmed_at IS NULL`, id, accountID, isNew, createdIdentity)
	return err
}

func (d *DB) FailLogin(ctx context.Context, id, msg string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_logins SET error=$2 WHERE id=$1`, id, msg)
	return err
}

// ConsumeLogin turns a confirmed login into a session exactly once.
func (d *DB) ConsumeLogin(ctx context.Context, id, secretHash string) (*Login, error) {
	return scanLogin(d.Pool.QueryRow(ctx, `UPDATE wai_logins SET consumed_at=now()
		WHERE id=$1 AND secret_hash=$2 AND confirmed_at IS NOT NULL AND consumed_at IS NULL AND expires_at > now() RETURNING `+loginCols, id, secretHash))
}

// CancelRecentLogins undoes the sign-ins an identity confirmed in the last hour: unused ones are
// dropped, keys created on those accounts since are revoked, freshly linked identities are removed.
func (d *DB) CancelRecentLogins(ctx context.Context, method, subject string) (int, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	const recent = `method=$1 AND subject=$2 AND confirmed_at > now() - interval '1 hour'`
	if _, err := tx.Exec(ctx, `UPDATE wai_api_keys k SET revoked_at=now() FROM wai_logins l
		WHERE l.account_id=k.account_id AND l.`+`method=$1 AND l.subject=$2 AND l.confirmed_at > now() - interval '1 hour'
		AND k.created_at >= l.confirmed_at AND k.revoked_at IS NULL`, method, subject); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM wai_identities WHERE provider=$1 AND subject=$2
		AND EXISTS (SELECT 1 FROM wai_logins WHERE `+recent+` AND created_identity)`, method, subject); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM wai_logins WHERE `+recent, method, subject)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), tx.Commit(ctx)
}

// ---- Settings ----

func (d *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := d.Pool.QueryRow(ctx, `SELECT value FROM wai_settings WHERE key=$1`, key).Scan(&v)
	return v, notFound(err)
}

func (d *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := d.Pool.Exec(ctx, `INSERT INTO wai_settings (key, value) VALUES ($1,$2) ON CONFLICT (key) DO UPDATE SET value=$2`, key, value)
	return err
}

// ---- Cleanup ----

// PruneAuth removes finished logins, expired sessions, and self-service accounts abandoned for a
// week: never claimed, never linked to a phone, and no key used since.
func (d *DB) PruneAuth(ctx context.Context) (accounts int64, err error) {
	if _, err = d.Pool.Exec(ctx, `DELETE FROM wai_logins WHERE created_at < now() - interval '1 day'`); err != nil {
		return 0, err
	}
	if _, err = d.Pool.Exec(ctx, `DELETE FROM wai_api_keys WHERE is_session AND expires_at < now()`); err != nil {
		return 0, err
	}
	tag, err := d.Pool.Exec(ctx, `DELETE FROM wai_accounts a WHERE a.origin='open' AND NOT a.is_admin AND a.created_at < now() - interval '7 days'
		AND NOT EXISTS (SELECT 1 FROM wai_identities i WHERE i.account_id=a.id)
		AND NOT EXISTS (SELECT 1 FROM wai_numbers n WHERE n.account_id=a.id AND n.phone IS NOT NULL)
		AND NOT EXISTS (SELECT 1 FROM wai_api_keys k WHERE k.account_id=a.id AND k.last_used_at > now() - interval '7 days')`)
	return tag.RowsAffected(), err
}
