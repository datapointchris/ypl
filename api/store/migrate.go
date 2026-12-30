package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrate applies every migration the database lacks, logged in as login,
// which has to be the database's owner. It runs before a server starts, from a
// job of its own, so a migration that fails stops the release rather than a
// server that is serving. goose's session lock holds back a second Migrate
// until the first ends. It returns how many migrations it applied.
func Migrate(ctx context.Context, login Login) (int, error) {
	config, err := login.connConfig("ypl-api migrate")
	if err != nil {
		return 0, err
	}
	db := stdlib.OpenDB(*config)
	defer func() { _ = db.Close() }()
	if err := waitForServer(ctx, login, db.PingContext); err != nil {
		return 0, err
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return 0, fmt.Errorf("prepare the migration lock: %w", err)
	}
	provider, err := migrationProvider(db, goose.WithSessionLocker(locker))
	if err != nil {
		return 0, err
	}
	applied, err := provider.Up(ctx)
	if err != nil {
		return 0, fmt.Errorf("apply migrations to %s: %w", login, err)
	}
	return len(applied), nil
}

// checkMigrated refuses a database that lacks a migration this release holds.
// The server's role cannot change the schema, so a server started before its
// release's migrations ran would fail on its first query of a new column.
func checkMigrated(ctx context.Context, pool *pgxpool.Pool) error {
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	provider, err := migrationProvider(db)
	if err != nil {
		return err
	}
	current, target, err := provider.GetVersions(ctx)
	if err != nil {
		return fmt.Errorf("read which migrations the database holds, which `ypl-api migrate` applies as its owner: %w", err)
	}
	if current < target {
		return fmt.Errorf("the database holds migrations up to %d and this release needs %d: run `ypl-api migrate` as the database's owner first", current, target)
	}
	return nil
}

func migrationProvider(db *sql.DB, options ...goose.ProviderOption) (*goose.Provider, error) {
	fsys, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, fsys, options...)
	if err != nil {
		return nil, fmt.Errorf("prepare migrations: %w", err)
	}
	return provider, nil
}
