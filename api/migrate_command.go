package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"syscall"

	"github.com/datapointchris/ypl/api/store"
)

// command runs the subcommand args name. migrate is the only one: it applies
// every migration the database lacks, logged in as the database's owner, which
// POSTGRES_USERNAME and POSTGRES_PASSWORD name for it. A release runs it from a
// job before the server starts, and the server refuses a database it has not
// reached.
func command(ctx context.Context, args []string) error {
	if len(args) != 1 || args[0] != "migrate" {
		return errors.New("usage: ypl-api, which serves, or ypl-api migrate, which applies the migrations as the database's owner")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	login, err := store.LoginFromEnv()
	if err != nil {
		return err
	}
	applied, err := store.Migrate(ctx, login)
	if err != nil {
		return fmt.Errorf("migrate %s: %w", login, err)
	}
	slog.Info("database migrated", "login", login.String(), "applied", applied)
	return nil
}
