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
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupstate"
)

const defaultSetupCheckTimeout = 2 * time.Minute

func runSetup(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("setup requires a target; supported targets: apply, update, rollback, recover, repair, backup, restore, uninstall, bootstrap, check")
	}
	switch args[0] {
	case "apply":
		return runSetupApply(args[1:], stdout, stderr)
	case "update":
		return runSetupUpdate(args[1:], stdout, stderr)
	case "rollback":
		return runSetupRollback(args[1:], stdout, stderr)
	case "recover":
		return runSetupRecover(args[1:], stdout, stderr)
	case "repair":
		return runSetupRepair(args[1:], stdout, stderr)
	case "backup":
		return runSetupBackup(args[1:], stdout, stderr)
	case "restore":
		return runSetupRestore(args[1:], stdout, stderr)
	case "uninstall":
		return runSetupUninstall(args[1:], stdout, stderr)
	case "bootstrap":
		return runSetupBootstrap(args[1:], stdout, stderr)
	case "check":
		return runSetupCheck(args[1:], stdout, stderr)
	case "database-probe":
		return runSetupDatabaseProbe(args[1:], stdout, stderr)
	case "media-runtime-probe":
		return runSetupMediaRuntimeProbe(args[1:], stdout, stderr)
	case "database-forward-probe":
		return runSetupDatabaseForwardProbe(args[1:], stdout, stderr)
	case "database-initialize":
		return runSetupDatabaseInitialize(args[1:], stdout, stderr)
	case "bootstrap-issue":
		return runSetupBootstrapIssue(args[1:], stdout, stderr)
	case "bootstrap-rotate":
		return runSetupBootstrapRotate(args[1:], stdout, stderr)
	case "bootstrap-verify":
		return runSetupBootstrapVerify(args[1:], stdout, stderr)
	case "credential-authority-probe":
		return runSetupCredentialAuthorityProbe(args[1:], stdout, stderr)
	case "backup-database":
		return runSetupBackupDatabase(args[1:], stdout, stderr)
	case "restore-database":
		return runSetupRestoreDatabase(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unsupported setup target %q; supported targets: apply, update, rollback, recover, repair, backup, restore, uninstall, bootstrap, check", args[0])
	}
}

type setupCheckDependencies struct {
	load                     func(setupcheck.ReleaseTarget) setupstate.Result
	inspectCore              func(context.Context, setupcheck.Input) setupcheck.Report
	inspectInfra             func(context.Context, setupcheck.Input) setupcheck.InfrastructureReport
	databaseProbe            func(context.Context) setupcheck.DatabaseObservation
	credentialAuthorityProbe func(context.Context, setupcheck.Input) setupcheck.Status
	httpReadinessProbe       func(context.Context, setupcheck.Input) setupcheck.Status
	newSignalScope           func() (context.Context, context.CancelFunc)
}

func runSetupCheck(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupCheckWithDependencies(args, stdout, stderr, setupCheckDependencies{
		load: func(target setupcheck.ReleaseTarget) setupstate.Result {
			return setupstate.LoadInstalled(target)
		},
		inspectCore: func(ctx context.Context, input setupcheck.Input) setupcheck.Report {
			return setupcheck.New(setupcheck.NewLinuxProbe()).InspectContext(ctx, input)
		},
		inspectInfra: func(ctx context.Context, input setupcheck.Input) setupcheck.InfrastructureReport {
			return setupcheck.NewInfrastructureInspector().WithMediaRuntimeAuthority(
				setupcheck.MediaRuntimeAuthorityObserverFunc(func(probeContext context.Context) setupcheck.MediaRuntimeAuthorityState {
					return newSetupMediaRuntimeProbeRunner().probe(probeContext, input.Installation)
				}),
			).InspectInfrastructure(ctx, input)
		},
		databaseProbe: newSetupDatabaseProbeRunner().probe,
		credentialAuthorityProbe: func(ctx context.Context, input setupcheck.Input) setupcheck.Status {
			return newSetupCredentialAuthorityProbeRunner().probe(ctx, input.Installation)
		},
		httpReadinessProbe: observeSetupHTTPReadiness,
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
	})
}

func runSetupCheckWithDependencies(args []string, stdout io.Writer, stderr io.Writer, dependencies setupCheckDependencies) error {
	flags := flag.NewFlagSet("galleryd setup check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonOutput := flags.Bool("json", false, "write the report as JSON")
	timeout := flags.Duration("timeout", defaultSetupCheckTimeout, "overall read-only check timeout")
	targetValue := flags.String("target", string(setupcheck.ReleaseTargetAuto), "release target: auto, current, or candidate")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected setup check argument %q", flags.Arg(0))
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	target, ok := parseSetupReleaseTarget(*targetValue)
	if !ok {
		return errors.New("--target must be auto, current, or candidate")
	}
	if dependencies.load == nil || dependencies.inspectCore == nil || dependencies.inspectInfra == nil || dependencies.databaseProbe == nil ||
		dependencies.credentialAuthorityProbe == nil || dependencies.httpReadinessProbe == nil || dependencies.newSignalScope == nil {
		return errors.New("setup check dependencies unavailable")
	}

	// Flags are completely validated before this fixed-path load touches setup
	// authority, so usage mistakes cannot leak into host inspection behavior.
	// The context begins before the bounded fixed-path load; a deadline reached
	// there prevents every subsequent inspector from starting.
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return errors.New("setup check dependencies unavailable")
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, *timeout)
	defer cancel()
	loaded := setupstate.Result{}
	if ctx.Err() == nil {
		loaded = dependencies.load(target)
	}
	aggregateInput := setupcheck.AggregateInput{
		Authority: authorityLoadCode(loaded.Code),
		Database:  setupcheck.DatabaseObservation{Topology: setupcheck.StatusBlocked, Capabilities: setupcheck.StatusBlocked, Schema: setupcheck.StatusBlocked},
	}
	if ctx.Err() == nil {
		aggregateInput.Core = dependencies.inspectCore(ctx, loaded.Input)
		if ctx.Err() == nil {
			aggregateInput.Infrastructure = dependencies.inspectInfra(ctx, loaded.Input)
		}
		if ctx.Err() == nil {
			aggregateInput.Database = dependencies.databaseProbe(ctx)
		}
		if ctx.Err() == nil && loaded.Code == setupstate.LoadReady {
			aggregateInput.CredentialAuthority = dependencies.credentialAuthorityProbe(ctx, loaded.Input)
		}
		if ctx.Err() == nil && loaded.Code == setupstate.LoadReady {
			aggregateInput.HTTPReadiness = dependencies.httpReadinessProbe(ctx, loaded.Input)
		}
	}
	report := setupcheck.ComposeAggregate(aggregateInput)
	if *jsonOutput {
		if err := setupcheck.WriteAggregateJSON(stdout, report); err != nil {
			return fmt.Errorf("write setup check JSON: %w", err)
		}
	} else if err := setupcheck.WriteAggregateHuman(stdout, report); err != nil {
		return fmt.Errorf("write setup check report: %w", err)
	}
	if !report.Supported {
		return errors.New("setup check failed")
	}
	return nil
}

func observeSetupHTTPReadiness(ctx context.Context, input setupcheck.Input) setupcheck.Status {
	if ctx == nil || ctx.Err() != nil {
		return setupcheck.StatusBlocked
	}
	result, err := setupapply.ObserveInstalledReadiness(ctx, input.Installation, input.ReleaseManifest.Revision)
	if err == nil && result.Status == setupapply.CandidateReadinessStatusReady {
		return setupcheck.StatusPass
	}
	if errors.Is(err, setupapply.ErrConflict) {
		return setupcheck.StatusFail
	}
	return setupcheck.StatusBlocked
}

func parseSetupReleaseTarget(value string) (setupcheck.ReleaseTarget, bool) {
	switch setupcheck.ReleaseTarget(value) {
	case setupcheck.ReleaseTargetAuto, setupcheck.ReleaseTargetCurrent, setupcheck.ReleaseTargetCandidate:
		return setupcheck.ReleaseTarget(value), true
	default:
		return "", false
	}
}

func authorityLoadCode(code setupstate.LoadCode) setupcheck.AuthorityLoadCode {
	switch code {
	case setupstate.LoadReady:
		return setupcheck.AuthorityLoadReady
	case setupstate.LoadInstallationUnavailable:
		return setupcheck.AuthorityLoadInstallationAbsent
	case setupstate.LoadReleaseStateUnavailable:
		return setupcheck.AuthorityLoadReleaseStateAbsent
	case setupstate.LoadLocalRootsUnavailable:
		return setupcheck.AuthorityLoadLocalRootsAbsent
	case setupstate.LoadReleaseEnvelopeUnavailable:
		return setupcheck.AuthorityLoadEnvelopeAbsent
	default:
		return ""
	}
}
