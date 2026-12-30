package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
)

// runForgetSecrets is the way out when the encryption key is lost.
func runForgetSecrets(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd forget-secrets", flag.ContinueOnError)
	flags.SetOutput(stderr)
	confirmed := flags.Bool("yes", false, "really remove the stored passwords and keys")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected forget-secrets argument %q", flags.Arg(0))
	}
	if !*confirmed {
		_, err := fmt.Fprint(stdout, `This is for a gallery whose encryption key is lost. It removes what only that key can open:
  - the keys of AI services, also those of service accounts
  - the app passwords of connected Nextcloud accounts, which then have to be connected again
  - Nextcloud connections that somebody is just setting up
  - the list of old app passwords that the gallery still wanted to delete in Nextcloud
  - the webhook with its secret
Photos, albums, tags, folders and accounts stay.

Nothing has been changed. Stop the gallery, then run "galleryd forget-secrets --yes".
`)
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// With one connection, every other one with the same name belongs to a
	// gallery process.
	pool, err := database.Open(ctx, cfg.DatabaseURL,
		database.PoolSettings{MaxConnections: 1, ConnectTimeout: cfg.DatabaseConnect})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.RequireCurrent(ctx, pool); err != nil {
		return err
	}
	forgotten, err := encryptionkey.Forget(ctx, pool, refuseWhileRunning)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, `Removed keys of AI services: %d
Removed app passwords: %d
Nextcloud accounts to connect again: %d
Cancelled Nextcloud connections: %d
Old app passwords that the gallery will not delete in Nextcloud any more: %d
Removed webhooks: %d

Start the gallery again. It uses the key file that is there, or creates a new one.
The removed app passwords stay valid in Nextcloud until you delete them there.
`, forgotten.APIKeys, forgotten.AppPasswords, forgotten.Accounts, forgotten.LoginFlows, forgotten.PasswordCleanups, forgotten.Webhooks)
	return err
}

func refuseWhileRunning(ctx context.Context, transaction pgx.Tx) error {
	var running bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND application_name = current_setting('application_name')
		)`).Scan(&running); err != nil {
		return fmt.Errorf("look for a running gallery: %w", err)
	}
	if running {
		return errors.New("the gallery is still running: stop it first, nothing has been changed")
	}
	return nil
}
