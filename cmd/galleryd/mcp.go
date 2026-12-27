package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mcpbridge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

type mcpAccessCommands interface {
	IssueAccess(context.Context, string, analysis.AccessSpec) (analysis.IssuedAccess, error)
	RevokeAccess(context.Context, string, string) (analysis.AccessContext, error)
}

type mcpCommandDependencies struct {
	open               func(context.Context) (mcpAccessCommands, func(), error)
	load               func(string) (mcpbridge.Connection, error)
	save               func(string, mcpbridge.Connection) error
	serve              func(context.Context, mcpbridge.Connection, string) error
	serveConfiguration func(context.Context, string) error
}

func runMCP(args []string, build buildinfo.Info, stdout, stderr io.Writer) error {
	return runMCPWithDependencies(args, build, stdout, stderr, mcpCommandDependencies{
		open: openMCPAccessCommands, load: mcpbridge.LoadConnection, save: mcpbridge.SaveConnection,
		serve: mcpbridge.Serve, serveConfiguration: mcpbridge.ServeConfiguration,
	})
}

func openMCPAccessCommands(ctx context.Context) (mcpAccessCommands, func(), error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("MCP database configuration is unavailable: %w", err)
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL, database.PoolSettings{MaxConnections: 2, MinConnections: 0, ConnectTimeout: cfg.DatabaseConnect})
	if err != nil {
		return nil, nil, fmt.Errorf("MCP database connection is unavailable: %w", err)
	}
	if err := database.RequireCurrent(ctx, pool); err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("MCP requires the current Gallery schema: %w", err)
	}
	repository, err := analysis.NewRepository(pool)
	if err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("MCP analysis authority is unavailable: %w", err)
	}
	return repository, pool.Close, nil
}

type mcpSourceIDs []string

func (ids *mcpSourceIDs) String() string         { return "" }
func (ids *mcpSourceIDs) Set(value string) error { *ids = append(*ids, value); return nil }

func runMCPWithDependencies(args []string, build buildinfo.Info, stdout, stderr io.Writer, dependencies mcpCommandDependencies) error {
	if len(args) == 0 {
		return errors.New("mcp requires serve, issue, or revoke")
	}
	switch args[0] {
	case "serve":
		flags := flag.NewFlagSet("galleryd mcp serve", flag.ContinueOnError)
		flags.SetOutput(stderr)
		path := flags.String("connection-file", "", "absolute path to a private scoped connection file")
		configurationOnly := flags.Bool("configuration-only", false, "serve local configuration proposals without a Gallery connection")
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return errors.New("invalid MCP serve flags")
		}
		connectionFileProvided := false
		flags.Visit(func(parsed *flag.Flag) {
			if parsed.Name == "connection-file" {
				connectionFileProvided = true
			}
		})
		if *configurationOnly {
			if flags.NArg() != 0 || connectionFileProvided {
				return errors.New("mcp serve --configuration-only cannot be combined with --connection-file or positional arguments")
			}
			if dependencies.serveConfiguration == nil {
				return errors.New("the local MCP configuration service is unavailable")
			}
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			if err := dependencies.serveConfiguration(ctx, build.Version); err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("the MCP transport stopped: %w", err)
			}
			return nil
		}
		if flags.NArg() != 0 || strings.TrimSpace(*path) == "" {
			return errors.New("mcp serve requires --connection-file and no positional arguments")
		}
		connection, err := dependencies.load(*path)
		if err != nil {
			return fmt.Errorf("the private MCP connection file could not be loaded: %w", err)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if err := dependencies.serve(ctx, connection, build.Version); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("the MCP transport stopped: %w", err)
		}
		return nil
	case "issue":
		return runMCPIssue(args[1:], stdout, stderr, dependencies)
	case "revoke":
		return runMCPRevoke(args[1:], stdout, stderr, dependencies)
	default:
		return errors.New("mcp requires serve, issue, or revoke")
	}
}

func runMCPIssue(args []string, stdout, stderr io.Writer, dependencies mcpCommandDependencies) error {
	flags := flag.NewFlagSet("galleryd mcp issue", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actor := flags.String("actor-user-id", "", "current library owner or manager UUID")
	library := flags.String("library-id", "", "library UUID to authorize")
	destination := flags.String("destination", "", "declared executing framework/model destination")
	approve := flags.Bool("approve-external-processing", false, "approve stripped JPEGs and analysis metadata for this destination")
	managed := flags.Bool("allow-managed", false, "approve managed inputs in the selected library")
	picture := flags.String("picture", "medium", "preview that the analysis gets: medium (768 px) or large (2560 px)")
	endpoint := flags.String("endpoint", "", "Gallery HTTPS origin or literal loopback HTTP origin")
	path := flags.String("connection-file", "", "new absolute private connection file; existing files are never overwritten")
	expires := flags.Duration("expires-in", 24*time.Hour, "access lifetime from five minutes to seven days")
	timeout := flags.Duration("timeout", 30*time.Second, "overall command timeout, at most two minutes")
	var sources mcpSourceIDs
	flags.Var(&sources, "source-binding-id", "approve an exact source binding owned by the principal; repeat for additional bindings")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errors.New("invalid MCP issue flags")
	}
	if flags.NArg() != 0 || !analysis.ValidUUID(*actor) || *endpoint == "" || *path == "" || *timeout <= 0 || *timeout > 2*time.Minute || *expires%time.Second != 0 {
		return analysis.ErrInvalidInput
	}
	spec, err := analysis.NormalizeAccess(analysis.AccessSpec{LibraryID: *library, Destination: *destination, ApproveExternal: *approve, AllowManaged: *managed, SourceBindingIDs: sources, Picture: media.PreviewSize(*picture), ExpiresInSeconds: int(*expires / time.Second)})
	if err != nil {
		return analysis.ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	commands, closeDB, err := dependencies.open(ctx)
	if err != nil {
		return err
	}
	defer closeDB()
	issued, err := commands.IssueAccess(ctx, *actor, spec)
	if err != nil {
		return err
	}
	connection := mcpbridge.Connection{Version: 1, Endpoint: *endpoint, AccessID: issued.Context.AccessID, LibraryID: issued.Context.LibraryID, Token: issued.Token, ExpiresAt: issued.Context.ExpiresAt}
	if err := dependencies.save(*path, connection); err != nil {
		// File publication failure must not leave a usable untracked grant. The
		// deletion-only operation does not require still-valid source approval.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if _, cleanupErr := commands.RevokeAccess(cleanupCtx, *actor, issued.Context.AccessID); cleanupErr != nil {
			return fmt.Errorf("MCP connection publication failed; revoke access ID %s", issued.Context.AccessID)
		}
		return errors.New("the private MCP connection file could not be written; new access was revoked")
	}
	return json.NewEncoder(stdout).Encode(struct {
		Status         string                 `json:"status"`
		Access         analysis.AccessContext `json:"access"`
		ConnectionFile string                 `json:"connection_file"`
	}{"issued", issued.Context, *path})
}

func runMCPRevoke(args []string, stdout, stderr io.Writer, dependencies mcpCommandDependencies) error {
	flags := flag.NewFlagSet("galleryd mcp revoke", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actor := flags.String("actor-user-id", "", "current library owner or manager UUID")
	accessID := flags.String("access-id", "", "exact analysis access UUID to revoke")
	timeout := flags.Duration("timeout", 30*time.Second, "overall command timeout, at most two minutes")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errors.New("invalid MCP revoke flags")
	}
	if flags.NArg() != 0 || !analysis.ValidUUID(*actor) || !analysis.ValidUUID(*accessID) || *timeout <= 0 || *timeout > 2*time.Minute {
		return analysis.ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	commands, closeDB, err := dependencies.open(ctx)
	if err != nil {
		return err
	}
	defer closeDB()
	result, err := commands.RevokeAccess(ctx, *actor, *accessID)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(struct {
		Status   string `json:"status"`
		AccessID string `json:"access_id"`
	}{"revoked", result.AccessID})
}
