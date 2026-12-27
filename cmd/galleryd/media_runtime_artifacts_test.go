package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
)

func completeRuntimeDoctorReport(suite string) media.DoctorReport {
	return media.DoctorReport{Status: "ok", Suite: suite,
		Codecs: []media.CodecProbe{{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"},
			{Name: "avif", Status: "ok"}, {Name: "jpeg-xl", Status: "ok"}},
		ColorProfile: &media.ColorProfileProbe{Status: "ok"},
		LibRaw: media.LibRawProbe{Status: "ok", RAWEnabled: true, DCRawLoadRegistered: true,
			CaptureMetadataContract: media.RawCaptureMetadataContract},
	}
}

func TestWorkerStartupBindsSmokeToStableReleaseArtifacts(t *testing.T) {
	for _, scenario := range []string{"stable", "stale before", "changed after", "capture error", "header failure", "codec failure"} {
		t.Run(scenario, func(t *testing.T) {
			snapshot := setupMediaRuntimeProbeSnapshot(t)
			captures, headers, probes := 0, 0, 0
			checks := mediaRuntimeChecks{
				capture: func(ctx context.Context, _ media.RuntimeArtifactOptions) (string, error) {
					captures++
					if deadline, ok := ctx.Deadline(); !ok || deadline.IsZero() {
						t.Fatal("startup capture has no bounded deadline")
					}
					if scenario == "capture error" {
						return "", errors.New("private local failure")
					}
					if scenario == "stale before" || (scenario == "changed after" && captures == 2) {
						return strings.Repeat("e", 64), nil
					}
					return snapshot.ArtifactDigest, nil
				},
				header: func(context.Context, string) bool { headers++; return scenario != "header failure" },
				probe: func(_ context.Context, options media.DoctorOptions) media.DoctorReport {
					probes++
					if options.Suite != media.DoctorSuiteQuick || options.Timeout != mediaWorkerStartupTimeout {
						t.Fatal("worker startup did not use bounded quick smoke")
					}
					report := completeRuntimeDoctorReport(media.DoctorSuiteQuick)
					if scenario == "codec failure" {
						report.Codecs[0].Status = "error"
					}
					return report
				},
			}
			got := qualifyMediaWorkerRuntime(context.Background(), snapshot, media.DoctorOptions{VIPSConcurrency: 1, Suite: media.DoctorSuiteRelease}, "header", checks)
			if got != (scenario == "stable") {
				t.Fatalf("startup accepted = %v for %s", got, scenario)
			}
			if (scenario == "stale before" || scenario == "capture error") && (headers != 0 || probes != 0) {
				t.Fatal("stale proof executed native smoke")
			}
			if scenario == "stable" && (captures != 2 || headers != 1 || probes != 1) {
				t.Fatalf("unexpected startup operations: %d captures, %d headers, %d probes", captures, headers, probes)
			}
		})
	}
}

func TestWorkerStartupRejectsInvalidAuthorityBeforeNativeExecution(t *testing.T) {
	for name, mutate := range map[string]func(*mediaruntime.Snapshot){
		"missing proof":        func(s *mediaruntime.Snapshot) { s.ArtifactDigest = "" },
		"malformed proof":      func(s *mediaruntime.Snapshot) { s.ArtifactDigest = strings.Repeat("D", 64) },
		"unbound proof":        func(s *mediaruntime.Snapshot) { s.ArtifactDigest = strings.Repeat("e", 64) },
		"profile digest":       func(s *mediaruntime.Snapshot) { s.Profile.ProfileDigest = strings.Repeat("e", 64) },
		"capability digest":    func(s *mediaruntime.Snapshot) { s.CapabilityDigest = strings.Repeat("e", 64) },
		"missing release fact": func(s *mediaruntime.Snapshot) { s.Facts.ICCQualified = false },
		"old contract":         func(s *mediaruntime.Snapshot) { s.ValidationContract = "media-doctor-release-v2" },
		"thread mismatch":      func(s *mediaruntime.Snapshot) { s.Profile.Limits.MaximumNativeThreadsPerJob = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := setupMediaRuntimeProbeSnapshot(t)
			mutate(&snapshot)
			checks := mediaRuntimeChecks{
				capture: func(context.Context, media.RuntimeArtifactOptions) (string, error) {
					t.Fatal("invalid authority captured artifacts")
					return "", nil
				},
				header: func(context.Context, string) bool { t.Fatal("invalid authority executed header"); return true },
				probe: func(context.Context, media.DoctorOptions) media.DoctorReport {
					t.Fatal("invalid authority executed smoke")
					return media.DoctorReport{}
				},
			}
			if qualifyMediaWorkerRuntime(context.Background(), snapshot, media.DoctorOptions{VIPSConcurrency: 1}, "header", checks) {
				t.Fatal("invalid authority accepted")
			}
		})
	}
}

func TestReleaseValidationRequiresFullSuiteAndMatchingArtifacts(t *testing.T) {
	for _, scenario := range []string{"stable", "changed after", "missing before", "header failure", "quick report", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			captures, probes := 0, 0
			proof := strings.Repeat("d", 64)
			checks := mediaRuntimeChecks{
				capture: func(context.Context, media.RuntimeArtifactOptions) (string, error) {
					captures++
					if scenario == "missing before" {
						return "", nil
					}
					if scenario == "changed after" && captures == 2 {
						return strings.Repeat("e", 64), nil
					}
					return proof, nil
				},
				header: func(context.Context, string) bool { return scenario != "header failure" },
				probe: func(_ context.Context, options media.DoctorOptions) media.DoctorReport {
					probes++
					if options.Suite != media.DoctorSuiteRelease {
						t.Fatal("validation skipped release suite")
					}
					if scenario == "cancelled" {
						cancel()
					}
					if scenario == "quick report" {
						return completeRuntimeDoctorReport(media.DoctorSuiteQuick)
					}
					return completeRuntimeDoctorReport(media.DoctorSuiteRelease)
				},
			}
			input := probeMediaRuntimeValidation(ctx, "11111111-1111-4111-8111-111111111111", mediaWorkerCommands{}, media.DoctorOptions{Suite: media.DoctorSuiteQuick}, checks)
			if (input.Status == "ok") != (scenario == "stable") {
				t.Fatalf("validation status = %s for %s", input.Status, scenario)
			}
			if scenario == "stable" && (input.ArtifactDigest != proof || captures != 2 || probes != 1) {
				t.Fatal("release result not bound to both captures")
			}
			if (scenario == "missing before" || scenario == "header failure") && probes != 0 {
				t.Fatal("invalid input reached release probe")
			}
		})
	}
}

func TestRuntimeQualificationRejectsCancelledOrMissingChecks(t *testing.T) {
	snapshot := setupMediaRuntimeProbeSnapshot(t)
	for _, ctx := range []context.Context{nil, cancelledContext(), context.Background()} {
		if qualifyMediaWorkerRuntime(ctx, snapshot, media.DoctorOptions{VIPSConcurrency: 1}, "header", mediaRuntimeChecks{}) {
			t.Fatal("missing checks accepted")
		}
		if input := probeMediaRuntimeValidation(ctx, snapshot.Profile.ProfileID, mediaWorkerCommands{}, media.DoctorOptions{}, mediaRuntimeChecks{}); input.Status != "error" {
			t.Fatal("missing checks validated")
		}
	}
	for _, proof := range []string{"", "malformed", strings.Repeat("D", 64)} {
		input := normalizeMediaRuntimeValidation(snapshot.Profile.ProfileID, completeRuntimeDoctorReport(media.DoctorSuiteRelease), proof)
		if input.Status != "error" || input.ArtifactDigest != "" || input.Facts.ReleaseSuiteSuccess {
			t.Fatal("unproven release report accepted")
		}
	}
}
