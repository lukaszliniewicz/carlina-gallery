package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
)

const (
	databaseWait       = 2 * time.Minute
	workerRestartFirst = time.Second
	workerRestartLast  = time.Minute
	// Docker waits ten seconds by default before it kills a container, the
	// Compose file asks for more.
	stopTimeout = 25 * time.Second
)

// runStart runs the whole gallery: it prepares the data folder and the
// database, then starts the server and its workers and keeps them running. It
// is what the container does.
func runStart(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd start", flag.ContinueOnError)
	flags.SetOutput(stderr)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected start argument %q", flags.Arg(0))
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" || cfg.CredentialKeyFile == "" {
		return errors.New("start needs CARLINA_DATABASE_URL and CARLINA_CREDENTIAL_KEY_FILE")
	}
	logger := newLogger(cfg.LogFormat, os.Stdout)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := prepareDataDirectories(cfg); err != nil {
		return err
	}
	if err := waitForDatabase(ctx, cfg, logger); err != nil {
		return err
	}
	if err := runMigrate([]string{"--timeout", "30m"}, stdout, stderr); err != nil {
		return fmt.Errorf("update the database: %w", err)
	}
	if err := prepareCredentialKey(ctx, cfg, logger); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find the program: %w", err)
	}
	supervisor := supervisor{executable: executable, stdout: stdout, stderr: stderr, logger: logger,
		restartFirst: workerRestartFirst, restartLast: workerRestartLast, stopTimeout: stopTimeout}
	workers, err := workerProcesses(cfg.ObservabilityAddress)
	if err != nil {
		return err
	}
	return supervisor.run(ctx, nil, workers)
}

// workerProcesses lists the workers that run next to the server. If the server
// has an address for metrics, the workers use the ports that follow it.
func workerProcesses(metrics string) ([]workerProcess, error) {
	workers := []workerProcess{
		{name: "source", args: []string{"worker", "source", "--watch", "--max-jobs", "4"}},
		{name: "media", args: []string{"worker", "media", "--watch", "--max-jobs", "1000"}},
		{name: "embedding", args: []string{"worker", "embedding", "--watch"}},
	}
	if metrics == "" {
		return workers, nil
	}
	host, port, err := net.SplitHostPort(metrics)
	if err != nil {
		return nil, fmt.Errorf("read the address for metrics: %w", err)
	}
	first, err := strconv.Atoi(port)
	if err != nil || first+len(workers) > 65535 {
		return nil, fmt.Errorf("the port for metrics must leave room for %d more", len(workers))
	}
	for index := range workers {
		workers[index].args = append(workers[index].args,
			"--observability-address", net.JoinHostPort(host, strconv.Itoa(first+index+1)))
	}
	return workers, nil
}

func prepareDataDirectories(cfg config.Config) error {
	for _, directory := range []string{
		cfg.PreviewDirectory, cfg.ModelDirectory, cfg.ManagedOriginalDirectory, cfg.BrowserUploadSpoolDirectory,
		filepath.Dir(cfg.CredentialKeyFile),
	} {
		if directory == "" {
			continue
		}
		err := os.MkdirAll(directory, 0o700)
		if err == nil {
			var probe *os.File
			if probe, err = os.CreateTemp(directory, ".write-check-*"); err == nil {
				err = errors.Join(probe.Close(), os.Remove(probe.Name()))
			}
		}
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("the gallery runs as user %d and may not write to %s: change the owner of the data folder to that user",
				os.Getuid(), directory)
		}
		if err != nil {
			return fmt.Errorf("prepare the data folder: %w", err)
		}
	}
	return nil
}

// prepareCredentialKey creates the key at the first start. Later it only makes
// sure that the key file is there and belongs to this gallery.
func prepareCredentialKey(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	pool, err := database.Open(ctx, cfg.DatabaseURL,
		database.PoolSettings{MaxConnections: 1, ConnectTimeout: cfg.DatabaseConnect})
	if err != nil {
		return err
	}
	defer pool.Close()
	known, err := encryptionkey.Known(ctx, pool)
	if err != nil {
		return err
	}
	if !known {
		created, err := createCredentialKey(cfg.CredentialKeyFile)
		if err != nil {
			return err
		}
		if created {
			logger.Info("created the key that protects saved passwords", "file", cfg.CredentialKeyFile)
		}
	}
	_, err = encryptionkey.Load(ctx, pool, cfg.CredentialKeyFile)
	return err
}

// createCredentialKey writes a new random key unless there is one already.
func createCredentialKey(path string) (bool, error) {
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("look for the credential key: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return false, fmt.Errorf("create the credential key: %w", err)
	}
	// The key appears under its name only when it is complete.
	file, err := os.CreateTemp(filepath.Dir(path), ".credential-key-*")
	if err != nil {
		return false, fmt.Errorf("create the credential key: %w", err)
	}
	defer os.Remove(file.Name()) //nolint:errcheck
	_, writeErr := file.Write(key)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return false, fmt.Errorf("write the credential key: %w", err)
	}
	// A link never replaces the key of another start that was faster.
	err = os.Link(file.Name(), path)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		// Some file systems have no links.
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return false, fmt.Errorf("write the credential key: %w", err)
	}
	return true, nil
}

func waitForDatabase(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	waitContext, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	for attempt := 0; ; attempt++ {
		pool, err := database.Open(waitContext, cfg.DatabaseURL,
			database.PoolSettings{MaxConnections: 1, ConnectTimeout: cfg.DatabaseConnect})
		if err == nil {
			pool.Close()
			return nil
		}
		if attempt == 0 {
			logger.Info("waiting for the database")
		}
		if !waitForWorkerPoll(waitContext, time.Second) {
			return fmt.Errorf("the database does not answer: %w", err)
		}
	}
}

type workerProcess struct {
	name string
	args []string
}

// supervisor runs the server and the workers as separate processes, so that a
// photo which crashes a worker does not take the web interface with it.
type supervisor struct {
	executable                             string
	stdout, stderr                         io.Writer
	logger                                 *slog.Logger
	restartFirst, restartLast, stopTimeout time.Duration
}

// run returns when the server ends or ctx is cancelled, after everything has
// stopped. Workers that end early are started again, with growing pauses.
func (supervisor supervisor) run(ctx context.Context, serverArgs []string, workers []workerProcess) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var group sync.WaitGroup
	for _, worker := range workers {
		group.Go(func() { supervisor.keepRunning(ctx, worker) })
	}
	err := supervisor.command(ctx, serverArgs).Run()
	stopped := ctx.Err() != nil
	cancel()
	group.Wait()
	if stopped {
		return nil
	}
	if err == nil {
		err = errors.New("it ended by itself")
	}
	return fmt.Errorf("the server stopped: %w", err)
}

func (supervisor supervisor) keepRunning(ctx context.Context, worker workerProcess) {
	pause := supervisor.restartFirst
	for ctx.Err() == nil {
		started := time.Now()
		err := supervisor.command(ctx, worker.args).Run()
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > supervisor.restartLast {
			pause = supervisor.restartFirst
		}
		supervisor.logger.Error("a worker stopped and will be started again",
			"worker", worker.name, "error", err, "in", pause)
		if !waitForWorkerPoll(ctx, pause) {
			return
		}
		pause = min(2*pause, supervisor.restartLast)
	}
}

// command ends its process politely when ctx is cancelled, and by force only
// after stopTimeout.
func (supervisor supervisor) command(ctx context.Context, args []string) *exec.Cmd {
	command := exec.CommandContext(ctx, supervisor.executable, args...)
	command.Stdout, command.Stderr = supervisor.stdout, supervisor.stderr
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = supervisor.stopTimeout
	return command
}
