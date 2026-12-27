package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type setupMediaRuntimeProbeRepositoryFunc func(context.Context) (mediaruntime.Snapshot, error)

func (function setupMediaRuntimeProbeRepositoryFunc) ResolveActive(ctx context.Context) (mediaruntime.Snapshot, error) {
	return function(ctx)
}

func TestInspectSetupMediaRuntimeMapsOnlyClosedAuthorityStates(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	valid := setupMediaRuntimeProbeSnapshot(t)
	for _, test := range []struct {
		name  string
		value mediaruntime.Snapshot
		err   error
		want  setupcheck.Status
	}{
		{name: "active", value: valid, want: setupMediaRuntimeProbeStatusActive},
		{name: "inactive", err: mediaruntime.ErrInactive, want: setupMediaRuntimeProbeStatusInactive},
		{name: "unavailable", err: mediaruntime.ErrUnavailable, want: setupMediaRuntimeProbeStatusBlocked},
		{name: "invalid active tuple", value: mediaruntime.Snapshot{ActivationGeneration: 1}, want: setupMediaRuntimeProbeStatusBlocked},
		{name: "private error", err: errors.New("private database identity"), want: setupMediaRuntimeProbeStatusBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			dependencies := setupMediaRuntimeProbeDependencies{
				openPool:  func(context.Context) (*pgxpool.Pool, error) { return &pgxpool.Pool{}, nil },
				closePool: func(*pgxpool.Pool) {},
				newRepository: func(*pgxpool.Pool) (setupMediaRuntimeProbeRepository, error) {
					return setupMediaRuntimeProbeRepositoryFunc(func(context.Context) (mediaruntime.Snapshot, error) {
						return test.value, test.err
					}), nil
				},
			}
			got := inspectSetupMediaRuntimeWithDependencies(context.Background(), document, dependencies)
			if got.Version != setupMediaRuntimeProbeVersion || got.Status != test.want {
				t.Fatalf("media runtime DTO = %#v, want status %q", got, test.want)
			}
		})
	}
}

func TestInspectSetupMediaRuntimeFailsClosedForInvalidInputAndDependencies(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	valid := setupMediaRuntimeProbeDependencies{
		openPool:  func(context.Context) (*pgxpool.Pool, error) { return &pgxpool.Pool{}, nil },
		closePool: func(*pgxpool.Pool) {},
		newRepository: func(*pgxpool.Pool) (setupMediaRuntimeProbeRepository, error) {
			return setupMediaRuntimeProbeRepositoryFunc(func(context.Context) (mediaruntime.Snapshot, error) {
				return setupMediaRuntimeProbeSnapshot(t), nil
			}), nil
		},
	}
	for _, test := range []struct {
		name   string
		ctx    context.Context
		doc    setup.InstallationDocument
		change func(*setupMediaRuntimeProbeDependencies)
	}{
		{name: "nil context", ctx: nil, doc: document},
		{name: "cancelled context", ctx: cancelledContext(), doc: document},
		{name: "invalid document", ctx: context.Background(), doc: setup.InstallationDocument{}},
		{name: "missing open", ctx: context.Background(), doc: document, change: func(value *setupMediaRuntimeProbeDependencies) { value.openPool = nil }},
		{name: "missing close", ctx: context.Background(), doc: document, change: func(value *setupMediaRuntimeProbeDependencies) { value.closePool = nil }},
		{name: "missing repository", ctx: context.Background(), doc: document, change: func(value *setupMediaRuntimeProbeDependencies) { value.newRepository = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			dependencies := valid
			if test.change != nil {
				test.change(&dependencies)
			}
			if got := inspectSetupMediaRuntimeWithDependencies(test.ctx, test.doc, dependencies); got != blockedSetupMediaRuntimeProbeDTO() {
				t.Fatalf("blocked media runtime DTO = %#v", got)
			}
		})
	}
}

func TestSetupMediaRuntimeProbeDTOIsStrictAndRedacted(t *testing.T) {
	for _, test := range []struct {
		name string
		data string
		ok   bool
	}{
		{name: "active", data: `{"version":1,"status":"active"}`, ok: true},
		{name: "inactive", data: `{"version":1,"status":"inactive"}`, ok: true},
		{name: "blocked", data: `{"version":1,"status":"blocked"}`, ok: true},
		{name: "unknown field", data: `{"version":1,"status":"active","profile_id":"private"}`},
		{name: "duplicate field", data: `{"version":1,"status":"active","status":"blocked"}`},
		{name: "missing version", data: `{"status":"active"}`},
		{name: "missing status", data: `{"version":1}`},
		{name: "wrong version", data: `{"version":2,"status":"active"}`},
		{name: "unknown status", data: `{"version":1,"status":"private"}`},
		{name: "trailing object", data: `{"version":1,"status":"active"}{}`},
		{name: "nul", data: "{\"version\":1,\"status\":\"active\"}\x00"},
		{name: "private error", data: `{"version":1,"status":"private database error /etc/key"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := decodeSetupMediaRuntimeProbeDTO([]byte(test.data))
			if ok != test.ok {
				t.Fatalf("decode ok = %v, want %v; state=%q", ok, test.ok, got)
			}
			if !ok && got != setupcheck.MediaRuntimeAuthorityBlocked {
				t.Fatalf("invalid DTO projected state %q", got)
			}
		})
	}
	if _, ok := decodeSetupMediaRuntimeProbeDTO(bytes.Repeat([]byte("x"), maxSetupMediaRuntimeProbeDTO+1)); ok {
		t.Fatal("oversized DTO accepted")
	}
	var output bytes.Buffer
	if err := runSetupMediaRuntimeProbeWithDependencies(nil, &output, func() bool { return true }, func() (setup.InstallationDocument, bool) {
		document, _ := setupCredentialAuthorityProbeFixture(t)
		return document, true
	}, func(context.Context, setup.InstallationDocument) setupMediaRuntimeProbeDTO {
		return setupMediaRuntimeProbeDTO{Version: setupMediaRuntimeProbeVersion, Status: setupMediaRuntimeProbeStatusActive}
	}); err != nil || !strings.Contains(output.String(), `"status":"active"`) || strings.Contains(output.String(), "private") {
		t.Fatalf("strict media DTO writer err=%v output=%q", err, output.String())
	}
}

func TestRunSetupMediaRuntimeProbeRequiresServiceIdentityAndNoArguments(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	inspect := func(context.Context, setup.InstallationDocument) setupMediaRuntimeProbeDTO {
		return setupMediaRuntimeProbeDTO{Version: setupMediaRuntimeProbeVersion, Status: setupMediaRuntimeProbeStatusInactive}
	}
	for _, test := range []struct {
		name     string
		args     []string
		identity bool
		load     bool
		wantErr  string
	}{
		{name: "argument", args: []string{"private"}, identity: true, load: true, wantErr: "setup media-runtime-probe accepts no arguments"},
		{name: "identity", identity: false, load: true, wantErr: errSetupMediaRuntimeProbeUnavailable.Error()},
		{name: "authority", identity: true, load: false, wantErr: errSetupMediaRuntimeProbeUnavailable.Error()},
		{name: "nil writer", identity: true, load: true, wantErr: errSetupMediaRuntimeProbeUnavailable.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			var writer io.Writer = &stdout
			if test.name == "nil writer" {
				writer = nil
			}
			err := runSetupMediaRuntimeProbeWithDependencies(test.args, writer, func() bool { return test.identity }, func() (setup.InstallationDocument, bool) {
				return document, test.load
			}, inspect)
			if err == nil || err.Error() != test.wantErr {
				t.Fatalf("error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func setupMediaRuntimeProbeSnapshot(t *testing.T) mediaruntime.Snapshot {
	t.Helper()
	input := mediaruntime.ProfileInput{
		MediaStackIdentity: "vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-deepzoom-raw-exif-v1-header-v1-render-v1",
		Limits: mediaruntime.Limits{
			MaximumInspectionSourceBytes: 2 << 30,
			MaximumSourcePixels:          250_000_000,
			MaximumSourceDimension:       65_535,
			MaximumDerivativeBytes:       512 << 20,
			MaximumDecodeBytes:           4 << 30,
			MaximumActiveMediaJobs:       2,
			MaximumNativeThreadsPerJob:   1,
		},
	}
	profileDigest, err := mediaruntime.ProfileDigest(input)
	if err != nil {
		t.Fatal(err)
	}
	facts := mediaruntime.CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}
	artifactDigest := strings.Repeat("d", 64) // Synthetic proof; this fixture performs no native qualification.
	capabilityDigest, err := mediaruntime.CapabilityDigest(profileDigest, input.MediaStackIdentity, artifactDigest, facts)
	if err != nil {
		t.Fatal(err)
	}
	return mediaruntime.Snapshot{
		ActivationGeneration: 1,
		Profile:              mediaruntime.Profile{ProfileID: "11111111-1111-4111-8111-111111111111", ProfileVersion: mediaruntime.ProfileVersion, ProfileDigest: profileDigest, MediaStackIdentity: input.MediaStackIdentity, Limits: input.Limits},
		ValidationID:         1, ValidationContract: mediaruntime.ValidationContract, ArtifactDigest: artifactDigest, CapabilityDigest: capabilityDigest, Facts: facts,
	}
}

func cancelledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
