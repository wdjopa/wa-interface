// Package db holds the Postgres schema and queries for wa-interface's own tables.
// whatsmeow keeps its session store in the same database (whatsmeow_* tables).
package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("not found")

type DB struct {
	Pool *pgxpool.Pool
}

func Open(ctx context.Context, url string) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if cfg.MaxConns < 20 {
		cfg.MaxConns = 20
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect database: %w", err)
	}
	d := &DB{Pool: pool}
	if err := d.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return d, nil
}

func (d *DB) Close() { d.Pool.Close() }

func (d *DB) migrate(ctx context.Context) error {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(727274001)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS wai_schema_version (version INT NOT NULL)`); err != nil {
		return err
	}
	var v int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM wai_schema_version`).Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		if _, err := tx.Exec(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO wai_schema_version (version) VALUES ($1)`, i+1); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

var migrations = []string{`
CREATE TABLE wai_accounts (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	email       TEXT,
	kind        TEXT NOT NULL DEFAULT 'human',
	is_admin    BOOLEAN NOT NULL DEFAULT FALSE,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE wai_api_keys (
	id            TEXT PRIMARY KEY,
	account_id    TEXT NOT NULL REFERENCES wai_accounts(id) ON DELETE CASCADE,
	name          TEXT NOT NULL,
	prefix        TEXT NOT NULL,
	hash          TEXT NOT NULL UNIQUE,
	scopes        TEXT[] NOT NULL,
	number_ids    TEXT[],
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_used_at  TIMESTAMPTZ,
	revoked_at    TIMESTAMPTZ
);
CREATE INDEX wai_api_keys_account ON wai_api_keys(account_id);

CREATE TABLE wai_invites (
	id          TEXT PRIMARY KEY,
	hash        TEXT NOT NULL UNIQUE,
	note        TEXT NOT NULL DEFAULT '',
	max_uses    INT NOT NULL DEFAULT 1,
	uses        INT NOT NULL DEFAULT 0,
	expires_at  TIMESTAMPTZ,
	created_by  TEXT,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE wai_numbers (
	id                     TEXT PRIMARY KEY,
	account_id             TEXT NOT NULL REFERENCES wai_accounts(id) ON DELETE CASCADE,
	label                  TEXT NOT NULL DEFAULT '',
	device_jid             TEXT UNIQUE,
	phone                  TEXT,
	push_name              TEXT,
	status                 TEXT NOT NULL DEFAULT 'pending',
	status_detail          TEXT,
	pair_token_hash        TEXT UNIQUE,
	pair_token_expires_at  TIMESTAMPTZ,
	rate_per_minute        INT NOT NULL DEFAULT 20,
	created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
	connected_at           TIMESTAMPTZ
);
CREATE INDEX wai_numbers_account ON wai_numbers(account_id);

CREATE TABLE wai_messages (
	id            BIGSERIAL PRIMARY KEY,
	number_id     TEXT NOT NULL REFERENCES wai_numbers(id) ON DELETE CASCADE,
	wa_id         TEXT NOT NULL,
	chat_jid      TEXT NOT NULL,
	chat_phone    TEXT,
	sender_jid    TEXT,
	sender_phone  TEXT,
	sender_name   TEXT,
	from_me       BOOLEAN NOT NULL,
	is_group      BOOLEAN NOT NULL DEFAULT FALSE,
	type          TEXT NOT NULL,
	text          TEXT,
	media         JSONB,
	extra         JSONB,
	reply_to      TEXT,
	status        TEXT NOT NULL DEFAULT 'received',
	source        TEXT NOT NULL DEFAULT 'whatsapp',
	edited        BOOLEAN NOT NULL DEFAULT FALSE,
	deleted       BOOLEAN NOT NULL DEFAULT FALSE,
	timestamp     TIMESTAMPTZ NOT NULL,
	raw           BYTEA,
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (number_id, wa_id)
);
CREATE INDEX wai_messages_chat ON wai_messages(number_id, chat_jid, timestamp DESC);
CREATE INDEX wai_messages_ts ON wai_messages(number_id, timestamp DESC);

CREATE TABLE wai_chats (
	number_id        TEXT NOT NULL REFERENCES wai_numbers(id) ON DELETE CASCADE,
	jid              TEXT NOT NULL,
	phone            TEXT,
	name             TEXT,
	is_group         BOOLEAN NOT NULL DEFAULT FALSE,
	last_message_at  TIMESTAMPTZ,
	last_message     TEXT,
	unread_count     INT NOT NULL DEFAULT 0,
	PRIMARY KEY (number_id, jid)
);
CREATE INDEX wai_chats_recent ON wai_chats(number_id, last_message_at DESC);

CREATE TABLE wai_webhooks (
	id            TEXT PRIMARY KEY,
	account_id    TEXT NOT NULL REFERENCES wai_accounts(id) ON DELETE CASCADE,
	number_id     TEXT REFERENCES wai_numbers(id) ON DELETE CASCADE,
	all_accounts  BOOLEAN NOT NULL DEFAULT FALSE,
	url           TEXT NOT NULL,
	secret        TEXT NOT NULL,
	events        TEXT[] NOT NULL,
	active        BOOLEAN NOT NULL DEFAULT TRUE,
	description   TEXT NOT NULL DEFAULT '',
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX wai_webhooks_account ON wai_webhooks(account_id);

CREATE TABLE wai_events (
	id          TEXT PRIMARY KEY,
	seq         BIGSERIAL UNIQUE,
	account_id  TEXT NOT NULL REFERENCES wai_accounts(id) ON DELETE CASCADE,
	number_id   TEXT,
	type        TEXT NOT NULL,
	payload     JSONB NOT NULL,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX wai_events_account_seq ON wai_events(account_id, seq);
CREATE INDEX wai_events_created ON wai_events(created_at);

CREATE TABLE wai_deliveries (
	id               TEXT PRIMARY KEY,
	webhook_id       TEXT NOT NULL REFERENCES wai_webhooks(id) ON DELETE CASCADE,
	event_id         TEXT NOT NULL REFERENCES wai_events(id) ON DELETE CASCADE,
	status           TEXT NOT NULL DEFAULT 'pending',
	attempts         INT NOT NULL DEFAULT 0,
	next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_status      INT,
	last_error       TEXT,
	created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
	delivered_at     TIMESTAMPTZ
);
CREATE INDEX wai_deliveries_pending ON wai_deliveries(next_attempt_at) WHERE status = 'pending';
CREATE INDEX wai_deliveries_webhook ON wai_deliveries(webhook_id, created_at DESC);
`, `
ALTER TABLE wai_accounts ADD COLUMN origin TEXT NOT NULL DEFAULT 'invite'; -- invite | open
ALTER TABLE wai_accounts ADD COLUMN claim_token_hash TEXT UNIQUE;
ALTER TABLE wai_accounts ADD COLUMN claim_expires_at TIMESTAMPTZ;
ALTER TABLE wai_api_keys ADD COLUMN expires_at TIMESTAMPTZ;
ALTER TABLE wai_api_keys ADD COLUMN is_session BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE wai_identities (
	provider    TEXT NOT NULL, -- whatsapp | email | google
	subject     TEXT NOT NULL, -- phone digits, lower-case email, Google user id
	account_id  TEXT NOT NULL REFERENCES wai_accounts(id) ON DELETE CASCADE,
	display     TEXT NOT NULL DEFAULT '',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (provider, subject)
);
CREATE INDEX wai_identities_account ON wai_identities(account_id);

CREATE TABLE wai_logins (
	id                TEXT PRIMARY KEY,
	method            TEXT NOT NULL,
	secret_hash       TEXT NOT NULL,
	code_hash         TEXT,
	subject           TEXT,
	claim_hash        TEXT, -- set when the login takes ownership through a claim link
	link_account_id   TEXT REFERENCES wai_accounts(id) ON DELETE CASCADE,
	account_id        TEXT REFERENCES wai_accounts(id) ON DELETE CASCADE,
	is_new            BOOLEAN NOT NULL DEFAULT FALSE,
	created_identity  BOOLEAN NOT NULL DEFAULT FALSE,
	error             TEXT,
	attempts          INT NOT NULL DEFAULT 0,
	created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
	expires_at        TIMESTAMPTZ NOT NULL,
	confirmed_at      TIMESTAMPTZ,
	consumed_at       TIMESTAMPTZ
);
CREATE INDEX wai_logins_code ON wai_logins(code_hash) WHERE confirmed_at IS NULL;

CREATE TABLE wai_settings (
	key    TEXT PRIMARY KEY,
	value  TEXT NOT NULL
);
`}
