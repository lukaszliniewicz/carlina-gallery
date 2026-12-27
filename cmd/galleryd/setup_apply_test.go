package main

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestRunSetupApplyValidatesAllFlagsBeforeAdmission(t *testing.T) {
	called, applied := false, false
	dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		called = true
		return setupapply.InitialPlan{}, setupapply.InitialReleaseAdmissionResult{Status: setupapply.InitialReleaseAdmissionStatusAdmitted}, nil
	})
	dependencies.apply = func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
		applied = true
		return setupapply.InitialApplyResult{}, nil
	}
	base := []string{
		"--release-dir", "/tmp/release",
		"--public-origin", "https://gallery.example.test",
		"--active-key-id", "credential-test-key",
	}
	invalid := [][]string{
		{"--unknown"},
		append(append([]string(nil), base...), "--release-dir", "/tmp/other"),
		append(append([]string(nil), base...), "--json", "--json"),
		append(append([]string(nil), base...), "--timeout", "1s", "--timeout", "2s"),
		append(append([]string(nil), base...), "--release-trust-key-id", "operator-choice"),
		append(append([]string(nil), base...), "trailing"),
		append(replaceSetupApplyArgument(base, "/tmp/release", "relative"), "--json"),
		append(replaceSetupApplyArgument(base, "/tmp/release", "/"), "--json"),
		append(append([]string(nil), base...), "--timeout", "0s"),
		append(append([]string(nil), base...), "--timeout", "91m"),
		replaceSetupApplyArgument(base, "https://gallery.example.test", "https://gallery.example.test/path"),
		append(append([]string(nil), base...), "--listen-origin", "http://127.0.0.1:8088/path"),
		append(append([]string(nil), base...), "--profile", "other"),
		append(append([]string(nil), base...), "--nextcloud-origin", "https://cloud.example.test", "--nextcloud-origin", "https://other.example.test"),
		append(append([]string(nil), base...), "--nextcloud-origin", "https://cloud.example.test/path"),
		replaceSetupApplyArgument(base, "credential-test-key", "active/key"),
		append(append([]string(nil), base...), "--data-root", "/tmp/release"),
		replaceSetupApplyArgument(base, "/tmp/release", "/opt/carlina-gallery/releases/candidate"),
	}
	for _, args := range invalid {
		called, applied = false, false
		if err := runSetupApplyWithDependencies(args, &bytes.Buffer{}, &bytes.Buffer{}, dependencies); err == nil {
			t.Fatalf("runSetupApplyWithDependencies(%q) error = nil", args)
		}
		if called || applied {
			t.Fatalf("admission/apply ran for invalid arguments %q: %t/%t", args, called, applied)
		}
	}
}

func TestRunSetupApplyAdmitsOnlySealedCoherentOpenVectorMapAuthority(t *testing.T) {
	called := false
	var received setupapply.InitialOptions
	dependencies := testSetupApplyDependencies(func(_ context.Context, options setupapply.InitialOptions, _ string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		called, received = true, options
		return setupApplyAdmittedPlan(t, options.PublicOrigin, options.ActiveKeyID), setupapply.InitialReleaseAdmissionResult{Status: setupapply.InitialReleaseAdmissionStatusAdmitted}, nil
	})
	dependencies.prevalidate = func(options setupapply.InitialOptions, _ string) error {
		received = options
		return nil
	}
	dependencies.apply = func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
		return completedSetupApplyResult(), nil
	}
	args := append(validSetupApplyArguments(),
		"--map-profile", "open-vector", "--map-style-path", "/maps/open/style.json",
		"--map-attribution", "Open data contributors", "--map-attribution-url", "https://example.test/credits",
		"--map-center", "19.5,50.1", "--map-initial-zoom", "6.5", "--map-bounds", "14,48,25,55",
		"--map-min-zoom", "3", "--map-max-zoom", "18",
	)
	if err := runSetupApplyWithDependencies(args, &bytes.Buffer{}, &bytes.Buffer{}, dependencies); err != nil || !called {
		t.Fatalf("runSetupApplyWithDependencies() error/called = %v/%t", err, called)
	}
	profile := received.MapOpenVector
	if received.MapProfile != "open-vector" || profile == nil || profile.StylePath != "/maps/open/style.json" ||
		profile.AttributionURL != "https://example.test/credits" || profile.Bounds == nil || profile.MinZoom == nil || profile.MaxZoom == nil {
		t.Fatalf("received map authority = %#v / %#v", received.MapProfile, profile)
	}

	for _, invalid := range [][]string{
		append(validSetupApplyArguments(), "--map-style-path", "/maps/open/style.json"),
		append(validSetupApplyArguments(), "--map-profile", "disabled", "--map-attribution", "Open data contributors"),
		append(validSetupApplyArguments(), "--map-profile", "local-fixture"),
		append(validSetupApplyArguments(), "--map-profile", "open-vector", "--map-style-path", "/maps/open/style.json", "--map-center", "19.5,50.1", "--map-initial-zoom", "6.5"),
		append(validSetupApplyArguments(), "--map-profile", "open-vector", "--map-style-path", "https://secret.example/style.json", "--map-attribution", "Open data contributors", "--map-center", "19.5,50.1", "--map-initial-zoom", "6.5"),
	} {
		called = false
		var stdout, stderr bytes.Buffer
		err := runSetupApplyWithDependencies(invalid, &stdout, &stderr, dependencies)
		if !errors.Is(err, setupapply.ErrInvalidInput) || called || stdout.String() != "setup apply: setup_apply_invalid_input\n" || stderr.Len() != 0 || strings.Contains(stdout.String(), "secret.example") || strings.Contains(err.Error(), "secret.example") {
			t.Fatalf("invalid map args result/called/output = %v/%t/%q", err, called, stdout.String())
		}
	}
}

func TestSetupApplyTimeoutBudgetCoversFixedMediaBuild(t *testing.T) {
	const minimumStageMargin = 15 * time.Minute
	if defaultSetupApplyTimeout-minimumSetupApplyMediaBuildBudget < minimumStageMargin {
		t.Fatalf("default setup apply timeout = %s, want at least %s over fixed media budget %s", defaultSetupApplyTimeout, minimumStageMargin, minimumSetupApplyMediaBuildBudget)
	}
	if maximumSetupApplyTimeout-minimumSetupApplyMediaBuildBudget < minimumStageMargin {
		t.Fatalf("maximum setup apply timeout = %s, want at least %s over fixed media budget %s", maximumSetupApplyTimeout, minimumStageMargin, minimumSetupApplyMediaBuildBudget)
	}
}

func TestRunSetupApplyRejectsRemovedReleaseTrustOverride(t *testing.T) {
	called := false
	dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		called = true
		return setupapply.InitialPlan{}, setupapply.InitialReleaseAdmissionResult{}, nil
	})
	var stdout, stderr bytes.Buffer
	err := runSetupApplyWithDependencies([]string{
		"--release-dir", "/tmp/release",
		"--public-origin", "https://gallery.example.test",
		"--active-key-id", "credential-test-key",
		"--release-trust-key-id", "operator-choice",
	}, &stdout, &stderr, dependencies)
	if !errors.Is(err, setupapply.ErrInvalidInput) || stdout.String() != "setup apply: setup_apply_invalid_input\n" || stderr.Len() != 0 || called {
		t.Fatalf("removed trust override error/stdout/stderr/called = %v/%q/%q/%t", err, stdout.String(), stderr.String(), called)
	}
}

func TestRunSetupApplyParserFailuresAreClosedAndRedacted(t *testing.T) {
	privateDirectory := "/private/release-location"
	privateOrigin := "https://secret-origin.example.test"
	privateKeyID := "secret-credential-key"
	for _, test := range []struct {
		name     string
		args     []string
		wantJSON bool
	}{
		{name: "unknown flag", args: []string{"--json", "--unknown=" + privateOrigin}, wantJSON: true},
		{name: "duplicate release directory", args: []string{"--json", "--release-dir", privateDirectory, "--release-dir", privateDirectory, "--public-origin", privateOrigin, "--active-key-id", privateKeyID}, wantJSON: true},
		{name: "malformed timeout", args: []string{"--json", "--release-dir", privateDirectory, "--public-origin", privateOrigin, "--active-key-id", privateKeyID, "--timeout", privateKeyID}, wantJSON: true},
		{name: "malformed JSON", args: []string{"--json=" + privateKeyID, "--release-dir", privateDirectory, "--public-origin", privateOrigin, "--active-key-id", privateKeyID}},
		{name: "trailing argument", args: []string{"--json", "--release-dir", privateDirectory, "--public-origin", privateOrigin, "--active-key-id", privateKeyID, privateOrigin}, wantJSON: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
				called = true
				return setupapply.InitialPlan{}, setupapply.InitialReleaseAdmissionResult{}, nil
			})
			var stdout, stderr bytes.Buffer
			err := runSetupApplyWithDependencies(test.args, &stdout, &stderr, dependencies)
			if !errors.Is(err, setupapply.ErrInvalidInput) || called {
				t.Fatalf("result/called = %v/%t", err, called)
			}
			wantOutput := "setup apply: setup_apply_invalid_input\n"
			if test.wantJSON {
				wantOutput = "{\"version\":1,\"status\":\"setup_apply_invalid_input\"}\n"
			}
			if stdout.String() != wantOutput || stderr.Len() != 0 {
				t.Fatalf("closed parser output = %q stderr=%q", stdout.String(), stderr.String())
			}
			for _, private := range []string{privateDirectory, privateOrigin, privateKeyID} {
				if strings.Contains(stdout.String(), private) || strings.Contains(stderr.String(), private) || strings.Contains(err.Error(), private) {
					t.Fatalf("parser exposed supplied value %q: stdout=%q stderr=%q err=%v", private, stdout.String(), stderr.String(), err)
				}
			}
		})
	}
}

func TestRunSetupApplyInvokesInjectedCoordinatorWithSealedAdmission(t *testing.T) {
	admitted, applied := 0, 0
	var seenPlan setupapply.InitialPlan
	var seenDirectory string
	dependencies := testSetupApplyDependencies(func(ctx context.Context, options setupapply.InitialOptions, directory string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		admitted++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("admission context has no deadline")
		}
		if options.ReleaseTrustKeyID != "" {
			t.Fatalf("CLI selected release trust key %q", options.ReleaseTrustKeyID)
		}
		plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
			PublicOrigin:            options.PublicOrigin,
			AllowedNextcloudOrigins: append([]string(nil), options.AllowedNextcloudOrigins...),
			ReleaseTrustKeyID:       "release-derived-from-signature",
			ActiveKeyID:             options.ActiveKeyID,
		})
		if err != nil {
			t.Fatal(err)
		}
		seenPlan, seenDirectory = plan, directory
		return plan, setupapply.InitialReleaseAdmissionResult{Status: setupapply.InitialReleaseAdmissionStatusAdmitted}, nil
	})
	dependencies.apply = func(ctx context.Context, plan setupapply.InitialPlan, directory string) (setupapply.InitialApplyResult, error) {
		applied++
		if _, ok := ctx.Deadline(); !ok || !reflect.DeepEqual(plan, seenPlan) || directory != seenDirectory {
			t.Fatalf("coordinator received unsealed admission handoff: deadline=%t plan=%#v directory=%q", ok, plan, directory)
		}
		return completedSetupApplyResult(), nil
	}
	var stdout bytes.Buffer
	err := runSetupApplyWithDependencies([]string{
		"--json",
		"--release-dir", "/tmp/release",
		"--public-origin", "https://gallery.example.test",
		"--nextcloud-origin", "https://cloud.example.test",
		"--active-key-id", "credential-test-key",
	}, &stdout, &bytes.Buffer{}, dependencies)
	if err != nil || admitted != 1 || applied != 1 {
		t.Fatalf("result/error/admission/apply = %q/%v/%d/%d", stdout.String(), err, admitted, applied)
	}
	if seenDirectory != "/tmp/release" || seenPlan.Authority.Installation.PublicOrigin != "https://gallery.example.test" ||
		!reflect.DeepEqual(seenPlan.Authority.Installation.AllowedNextcloudOrigins, []string{"https://cloud.example.test"}) ||
		seenPlan.Authority.Installation.DataRoot != "/srv/nc-gallery" || seenPlan.Authority.Installation.ListenOrigin != "http://127.0.0.1:8088" {
		t.Fatalf("sealed admission input = %#v / %q", seenPlan.Authority.Installation, seenDirectory)
	}
	if got := stdout.String(); got != "{\"version\":1,\"status\":\"setup_apply_completed\",\"stages\":{\"authority\":\"completed\",\"identity\":\"completed\",\"key_material\":\"completed\",\"postgresql\":\"completed\",\"runtime\":\"completed\",\"release\":\"completed\",\"media\":\"completed\",\"local_ai\":\"not_applicable\",\"activation\":\"completed\",\"bootstrap\":\"completed\"}}\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestRunSetupApplyEmptyTrustFailsBeforeAdmissionOrCoordinator(t *testing.T) {
	admitted, applied := 0, 0
	dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		admitted++
		return setupapply.InitialPlan{}, setupapply.InitialReleaseAdmissionResult{}, nil
	})
	dependencies.initialTrustAvailable = func() bool { return false }
	dependencies.apply = func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
		applied++
		return completedSetupApplyResult(), nil
	}
	var stdout bytes.Buffer
	err := runSetupApplyWithDependencies(validSetupApplyArguments("--json"), &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrReleaseTrustUnavailable) || admitted != 0 || applied != 0 {
		t.Fatalf("empty trust error/admission/apply = %v/%d/%d", err, admitted, applied)
	}
	if stdout.String() != "{\"version\":1,\"status\":\"release_trust_unavailable\"}\n" {
		t.Fatalf("empty trust output = %q", stdout.String())
	}
}

func TestRunSetupApplyProductionTrustReachesCandidateValidationBeforeMutation(t *testing.T) {
	var stdout bytes.Buffer
	err := runSetupApply([]string{
		"--json",
		"--release-dir", "/definitely-not-a-carlina-release",
		"--public-origin", "https://gallery.example.test",
		"--active-key-id", "credential-test-key",
	}, &stdout, &bytes.Buffer{})
	if !errors.Is(err, setupapply.ErrUnsafe) {
		t.Fatalf("production apply error = %v", err)
	}
	if got := stdout.String(); got != "{\"version\":1,\"status\":\"setup_apply_unsafe\"}\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestSetupApplyProductionDependenciesWireFixedCoordinator(t *testing.T) {
	dependencies := newSetupApplyProductionDependencies()
	if dependencies.admit == nil || dependencies.initialTrustAvailable == nil || dependencies.prevalidate == nil || dependencies.newSignalScope == nil || dependencies.apply == nil {
		t.Fatal("production setup apply dependencies are incomplete")
	}
}

func TestRunSetupApplyProjectsPendingRecoveryAndTextStages(t *testing.T) {
	plan := setupApplyAdmittedPlan(t, "https://gallery.example.test", "credential-test-key")
	dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		return plan, setupapply.InitialReleaseAdmissionResult{Status: setupapply.InitialReleaseAdmissionStatusAdmitted}, nil
	})
	pending := completedSetupApplyResult()
	pending.Bootstrap = setupapply.InitialApplyStagePendingRecovery
	dependencies.apply = func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
		return pending, setupapply.ErrBootstrapPending
	}
	var jsonOutput bytes.Buffer
	err := runSetupApplyWithDependencies(validSetupApplyArguments("--json"), &jsonOutput, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrBootstrapPending) || jsonOutput.String() != "{\"version\":1,\"status\":\"pending_recovery\",\"stages\":{\"authority\":\"completed\",\"identity\":\"completed\",\"key_material\":\"completed\",\"postgresql\":\"completed\",\"runtime\":\"completed\",\"release\":\"completed\",\"media\":\"completed\",\"local_ai\":\"not_applicable\",\"activation\":\"completed\",\"bootstrap\":\"pending_recovery\"}}\n" {
		t.Fatalf("pending error/output = %v/%q", err, jsonOutput.String())
	}

	dependencies.apply = func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
		return completedSetupApplyResult(), nil
	}
	var textOutput bytes.Buffer
	err = runSetupApplyWithDependencies(validSetupApplyArguments(), &textOutput, &bytes.Buffer{}, dependencies)
	if err != nil || textOutput.String() != "setup apply: setup_apply_completed\nauthority: completed\nidentity: completed\nkey_material: completed\npostgresql: completed\nruntime: completed\nrelease: completed\nmedia: completed\nactivation: completed\nbootstrap: completed\n" {
		t.Fatalf("success error/output = %v/%q", err, textOutput.String())
	}
}

func TestRunSetupApplyCoordinatorErrorsAndResultsAreClosedAndRedacted(t *testing.T) {
	privateDirectory := "/private/release-location"
	privateOrigin := "https://secret-origin.example.test"
	privateKeyID := "secret-credential-key"
	plan := setupApplyAdmittedPlan(t, privateOrigin, privateKeyID)
	for _, test := range []struct {
		name       string
		applyError error
		result     setupapply.InitialApplyResult
		wantStatus string
		wantError  error
	}{
		{name: "invalid", applyError: setupapply.ErrInvalidInput, wantStatus: "setup_apply_invalid_input", wantError: setupapply.ErrInvalidInput},
		{name: "conflict", applyError: setupapply.ErrConflict, wantStatus: "setup_apply_conflict", wantError: setupapply.ErrConflict},
		{name: "unsafe", applyError: setupapply.ErrUnsafe, wantStatus: "setup_apply_unsafe", wantError: setupapply.ErrUnsafe},
		{name: "unsupported", applyError: setupapply.ErrUnsupported, wantStatus: "setup_apply_unsupported", wantError: setupapply.ErrUnsupported},
		{name: "lock", applyError: setupapply.ErrLockUnavailable, wantStatus: "setup_apply_unavailable", wantError: errSetupApplyUnavailable},
		{name: "private child failure", applyError: errors.New("private failure " + privateDirectory), wantStatus: "setup_apply_unavailable", wantError: errSetupApplyUnavailable},
		{name: "invalid result", result: setupapply.InitialApplyResult{Authority: "private-stage"}, wantStatus: "setup_apply_unavailable", wantError: errSetupApplyUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
				return plan, setupapply.InitialReleaseAdmissionResult{Status: setupapply.InitialReleaseAdmissionStatusAdmitted}, nil
			})
			dependencies.apply = func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
				return test.result, test.applyError
			}
			var stdout, stderr bytes.Buffer
			err := runSetupApplyWithDependencies([]string{"--json", "--release-dir", privateDirectory, "--public-origin", privateOrigin, "--active-key-id", privateKeyID}, &stdout, &stderr, dependencies)
			if !errors.Is(err, test.wantError) || stdout.String() != "{\"version\":1,\"status\":\""+test.wantStatus+"\"}\n" || stderr.Len() != 0 {
				t.Fatalf("error/stdout/stderr = %v/%q/%q", err, stdout.String(), stderr.String())
			}
			for _, private := range []string{privateDirectory, privateOrigin, privateKeyID} {
				if strings.Contains(stdout.String(), private) || strings.Contains(stderr.String(), private) || strings.Contains(err.Error(), private) {
					t.Fatalf("coordinator output leaked %q: stdout=%q stderr=%q err=%v", private, stdout.String(), stderr.String(), err)
				}
			}
		})
	}
}

func TestRunSetupApplyCancellationAndErrorsAreRedacted(t *testing.T) {
	privateDirectory := "/private/release-location"
	privateOrigin := "https://secret-origin.example.test"
	privateKeyID := "secret-credential-key"
	base, stop := context.WithCancel(context.Background())
	stop()
	dependencies := testSetupApplyDependencies(func(ctx context.Context, _ setupapply.InitialOptions, _ string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		if ctx.Err() == nil {
			t.Fatal("cancelled parent context did not reach admission")
		}
		return setupapply.InitialPlan{}, setupapply.InitialReleaseAdmissionResult{}, setupapply.ErrUnavailable
	})
	dependencies.newSignalScope = func() (context.Context, context.CancelFunc) { return base, func() {} }
	var stdout bytes.Buffer
	err := runSetupApplyWithDependencies([]string{
		"--json",
		"--release-dir", privateDirectory,
		"--public-origin", privateOrigin,
		"--active-key-id", privateKeyID,
		"--timeout", "1s",
	}, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, errSetupApplyUnavailable) {
		t.Fatalf("cancelled apply error = %v", err)
	}
	output := stdout.String()
	if output != "{\"version\":1,\"status\":\"setup_apply_unavailable\"}\n" || strings.Contains(output, privateDirectory) || strings.Contains(output, privateOrigin) || strings.Contains(output, privateKeyID) {
		t.Fatalf("redaction-safe output = %q", output)
	}
}

func TestRunSetupApplyRejectsIncompleteInput(t *testing.T) {
	dependencies := testSetupApplyDependencies(func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
		t.Fatal("invalid authority reached admission")
		return setupapply.InitialPlan{}, setupapply.InitialReleaseAdmissionResult{}, nil
	})
	for _, args := range [][]string{
		{"--release-dir", "/tmp/release"},
	} {
		var stdout bytes.Buffer
		err := runSetupApplyWithDependencies(args, &stdout, &bytes.Buffer{}, dependencies)
		if err == nil {
			t.Fatalf("invalid inputs %q returned nil", args)
		}
		if stdout.String() != "setup apply: setup_apply_invalid_input\n" {
			t.Fatalf("incomplete input status: %q", stdout.String())
		}
	}
}

func testSetupApplyDependencies(admit func(context.Context, setupapply.InitialOptions, string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error)) setupApplyDependencies {
	return setupApplyDependencies{
		admit:                 admit,
		initialTrustAvailable: func() bool { return true },
		prevalidate:           setupapply.ValidateInitialAdmissionOptions,
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return context.Background(), func() {}
		},
		apply: func(context.Context, setupapply.InitialPlan, string) (setupapply.InitialApplyResult, error) {
			return setupapply.InitialApplyResult{}, errSetupApplyUnavailable
		},
	}
}

func completedSetupApplyResult() setupapply.InitialApplyResult {
	return setupapply.InitialApplyResult{
		Authority: setupapply.InitialApplyStageCompleted, Identity: setupapply.InitialApplyStageCompleted,
		KeyMaterial: setupapply.InitialApplyStageCompleted, PostgreSQL: setupapply.InitialApplyStageCompleted,
		Runtime: setupapply.InitialApplyStageCompleted, Release: setupapply.InitialApplyStageCompleted,
		Media: setupapply.InitialApplyStageCompleted, Activation: setupapply.InitialApplyStageCompleted,
		LocalAI:   setupapply.InitialApplyStageNotApplicable,
		Bootstrap: setupapply.InitialApplyStageCompleted,
	}
}

func setupApplyAdmittedPlan(t *testing.T, origin, keyID string) setupapply.InitialPlan {
	t.Helper()
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{PublicOrigin: origin, ReleaseTrustKeyID: "release-derived-from-signature", ActiveKeyID: keyID})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func validSetupApplyArguments(extra ...string) []string {
	arguments := []string{"--release-dir", "/tmp/release", "--public-origin", "https://gallery.example.test", "--active-key-id", "credential-test-key"}
	return append(extra, arguments...)
}

func replaceSetupApplyArgument(args []string, old, new string) []string {
	result := append([]string(nil), args...)
	for index, value := range result {
		if value == old {
			result[index] = new
			return result
		}
	}
	return result
}
