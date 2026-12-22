package db

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// An existing installation (schema 1) must upgrade without losing its accounts or keys.
func TestUpgradeFromFirstSchema(t *testing.T) {
	url := os.Getenv("WAI_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("WAI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `DROP SCHEMA IF EXISTS upgrade CASCADE; CREATE SCHEMA upgrade`); err != nil {
		t.Fatal(err)
	}
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:1]
	scoped := url + "&search_path=upgrade"
	d, err := Open(ctx, scoped)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO wai_accounts (id, name, kind) VALUES ('acc_old','Old','human');
		INSERT INTO wai_api_keys (id, account_id, name, prefix, hash, scopes) VALUES ('key_old','acc_old','k','wai_x','h','{manage}')`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	migrations = all
	if d, err = Open(ctx, scoped); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	k, a, err := d.GetAPIKeyByHash(ctx, "h")
	if err != nil || a.ID != "acc_old" || a.Origin != "invite" || k.ExpiresAt != nil || k.IsSession {
		t.Fatalf("old key broken after upgrade: %+v %+v %v", k, a, err)
	}
}
