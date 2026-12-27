package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

const mediaWorkerStartupTimeout = 10 * time.Second

// These are the three concrete operations at the native qualification boundary.
// Keeping them explicit also permits drift and cancellation tests without native
// execution or a database.
type mediaRuntimeChecks struct {
	capture func(context.Context, media.RuntimeArtifactOptions) (string, error)
	header  func(context.Context, string) bool
	probe   func(context.Context, media.DoctorOptions) media.DoctorReport
}

func nativeMediaRuntimeChecks() mediaRuntimeChecks {
	return mediaRuntimeChecks{
		capture: media.RuntimeArtifactDigest,
		header:  media.VIPSHeaderHealthyIsolated,
		probe:   probeMediaRuntime,
	}
}

func (checks mediaRuntimeChecks) valid() bool {
	return checks.capture != nil && checks.header != nil && checks.probe != nil
}

func validMediaRuntimeArtifactDigest(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

func resolveMediaRuntimeCommands(commands mediaWorkerCommands) (mediaWorkerCommands, bool) {
	resolve := func(command string) (string, bool) {
		path, err := exec.LookPath(command)
		if err != nil {
			return "", false
		}
		path, err = filepath.Abs(path)
		return path, err == nil && filepath.IsAbs(path) && filepath.Clean(path) == path
	}
	var ok bool
	if commands.VIPS, ok = resolve(commands.VIPS); !ok {
		return mediaWorkerCommands{}, false
	}
	if commands.VIPSHeader == "" {
		commands.VIPSHeader = filepath.Join(filepath.Dir(commands.VIPS), "carlina-vipsheader")
	}
	if commands.VIPSHeader, ok = resolve(commands.VIPSHeader); !ok {
		return mediaWorkerCommands{}, false
	}
	if commands.LibRawCapabilities, ok = resolve(commands.LibRawCapabilities); !ok {
		return mediaWorkerCommands{}, false
	}
	if commands.ICCProfile != "" {
		var err error
		commands.ICCProfile, err = filepath.Abs(commands.ICCProfile)
		if err != nil {
			return mediaWorkerCommands{}, false
		}
	}
	return commands, true
}

func captureMediaRuntimeProof(ctx context.Context, commands mediaWorkerCommands, checks mediaRuntimeChecks) (string, bool) {
	proofContext, finish := observability.Start(ctx, observability.StartupArtifacts)
	digest, err := checks.capture(proofContext, media.RuntimeArtifactOptions{
		VIPSCommand: commands.VIPS, VIPSHeaderCommand: commands.VIPSHeader,
		LibRawCapabilitiesCommand: commands.LibRawCapabilities, ICCProfile: commands.ICCProfile,
	})
	if err != nil || ctx.Err() != nil || !validMediaRuntimeArtifactDigest(digest) {
		finish(observability.Failed)
		return "", false
	}
	finish(observability.OK)
	return digest, true
}

// A successful v3 validation binds the full release result to stable artifacts
// on both sides of the probe. Only that opaque digest is persisted; the local
// file inventory and loader output never enter the database or public result.
func probeMediaRuntimeValidation(ctx context.Context, profileID string, commands mediaWorkerCommands, options media.DoctorOptions, checks mediaRuntimeChecks) mediaruntime.ValidationInput {
	failed := normalizeMediaRuntimeValidation(profileID, media.DoctorReport{}, "")
	if ctx == nil || ctx.Err() != nil || !checks.valid() {
		return failed
	}
	before, ok := captureMediaRuntimeProof(ctx, commands, checks)
	if !ok || !checks.header(ctx, commands.VIPSHeader) || ctx.Err() != nil {
		return failed
	}
	options.VIPSCommand = commands.VIPS
	options.LibRawCapabilitiesCommand = commands.LibRawCapabilities
	options.ICCProfile = commands.ICCProfile
	options.Suite = media.DoctorSuiteRelease
	report := checks.probe(ctx, options)
	after, ok := captureMediaRuntimeProof(ctx, commands, checks)
	if !ok || before != after {
		return failed
	}
	return normalizeMediaRuntimeValidation(profileID, report, before)
}

func healthyQuickMediaRuntime(report media.DoctorReport) bool {
	return report.Status == "ok" && report.Suite == media.DoctorSuiteQuick &&
		exactReleaseCodecSet(report.Codecs) && report.LibRaw.Status == "ok" &&
		report.LibRaw.RAWEnabled && report.LibRaw.DCRawLoadRegistered &&
		report.LibRaw.CaptureMetadataContract == media.RawCaptureMetadataContract
}
