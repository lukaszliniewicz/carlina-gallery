package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func runAdmin(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("admin requires a target; supported targets: bootstrap")
	}
	switch args[0] {
	case "bootstrap":
		return runAdminBootstrap(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unsupported admin target %q; supported targets: bootstrap", args[0])
	}
}

func runAdminBootstrap(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd admin bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	username := flags.String("username", "", "lowercase local administrator username")
	displayName := flags.String("display-name", "", "administrator display name")
	email := flags.String("email", "", "optional administrator email")
	passwordFile := flags.String("password-file", "", "protected file containing the initial password")
	jsonOutput := flags.Bool("json", false, "write the created user as JSON")
	timeout := flags.Duration("timeout", 2*time.Minute, "overall operation timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected admin bootstrap argument %q", flags.Arg(0))
	}
	if strings.TrimSpace(*username) == "" {
		return fmt.Errorf("--username is required")
	}
	if strings.TrimSpace(*displayName) == "" {
		return fmt.Errorf("--display-name is required")
	}
	if strings.TrimSpace(*passwordFile) == "" {
		return fmt.Errorf("--password-file is required; passwords are never accepted in command arguments or environment variables")
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	password, err := readPasswordFile(*passwordFile)
	if err != nil {
		return err
	}
	defer clearBytes(password)

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	operationContext, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	pool, err := database.Open(operationContext, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns, MinConnections: 0, ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.RequireCurrent(operationContext, pool); err != nil {
		return err
	}
	hasher, err := identity.NewArgon2idHasher(identity.DefaultArgon2Parameters())
	if err != nil {
		return err
	}
	repository, err := identity.New(pool, hasher, identity.SessionPolicy{
		IdleTimeout: cfg.AuthSessionIdle, AbsoluteTimeout: cfg.AuthSessionAbsolute,
		MapFilterTTL: cfg.AuthMapFilterTTL, LoginFailureLimit: int(cfg.AuthLoginFailureLimit),
		LoginLockDuration: cfg.AuthLoginLockDuration, PasswordConcurrency: int(cfg.AuthPasswordConcurrency),
	})
	if err != nil {
		return err
	}
	user, err := repository.BootstrapAdmin(operationContext, identity.BootstrapInput{
		Username: *username, DisplayName: *displayName, Email: *email, Password: password,
	}, "cli-admin-bootstrap")
	if err != nil {
		return err
	}
	if *jsonOutput {
		return writeJSON(stdout, user)
	}
	_, err = fmt.Fprintf(stdout, "Administrator created: %s (%s)\n", user.DisplayName, user.ID)
	return err
}

func readPasswordFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open password file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect password file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() < 12 || info.Size() > 1026 {
		return nil, fmt.Errorf("password file must be a regular file containing at most 1024 password bytes plus one line ending")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("password file must not be accessible to group or other users")
	}
	password, err := io.ReadAll(io.LimitReader(file, 1027))
	if err != nil {
		return nil, fmt.Errorf("read password file: %w", err)
	}
	if len(password) > 1026 {
		clearBytes(password)
		return nil, fmt.Errorf("password file must contain at most 1024 password bytes plus one line ending")
	}
	password = trimOneLineEnding(password)
	if err := identity.ValidatePassword(password); err != nil {
		clearBytes(password)
		return nil, err
	}
	return password, nil
}

func trimOneLineEnding(value []byte) []byte {
	if len(value) > 0 && value[len(value)-1] == '\n' {
		value = value[:len(value)-1]
		if len(value) > 0 && value[len(value)-1] == '\r' {
			value = value[:len(value)-1]
		}
	}
	return value
}

func clearBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
