package media

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func writeCohortTestICCProfile(t *testing.T, directory string) string {
	t.Helper()
	path := filepath.Join(directory, "cohort-test.icc")
	if err := os.WriteFile(path, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write cohort ICC fixture: %v", err)
	}
	return path
}

func TestProbeCohortExercisesSharedSourceTargetsWithoutLeakingPaths(t *testing.T) {
	root := t.TempDir()
	profilePath := writeCohortTestICCProfile(t, root)
	fake := &cohortFakeRunner{}
	report := probeCohort(
		context.Background(),
		DoctorOptions{VIPSCommand: "test-vips", ICCProfile: profilePath, CohortIterations: 1},
		newMeasuredCommandRunner(fake), expectedVIPSVersion, root,
	)
	if !report.Healthy() || report.Status != "ok" || report.Evidence != cohortEvidenceLabel || report.Version != cohortEvidenceVersion || report.TargetProfile != CohortTargetProfileRecommended || report.Iterations != 1 {
		t.Fatalf("cohort report = %+v", report)
	}
	if report.Encoder != (CohortEncoder{Name: "libvips", Version: expectedVIPSVersion}) || len(report.Sources) != 7 {
		t.Fatalf("cohort identity/sources = %+v", report)
	}
	for _, source := range report.Sources[:6] {
		if source.Status != "ok" || source.SampleCount != 1 || source.SourceCopyCount != 1 || source.DecodeNormalizationCommandCount != 1 || source.TargetCount != 2 || source.OutputBytes < 1 || source.ConfiguredDecodeMemoryEstimateBytes < 1 || len(source.Stages) != 3 {
			t.Errorf("source = %+v", source)
		}
		if source.Stages[0].Name != "shared_source" || source.Stages[1].Name != "catalogue_jpeg_768" || source.Stages[2].Name != "browsing_avif_2560" {
			t.Errorf("stage order = %+v", source.Stages)
		}
		for _, stage := range source.Stages {
			if stage.SampleCount != 1 || len(stage.Samples) != 1 || stage.WallP50MS != stage.Samples[0].WallMS || stage.WallP95MS != stage.Samples[0].WallMS {
				t.Errorf("stage = %+v", stage)
			}
		}
	}
	if raw := report.Sources[6]; raw.Class != "raw" || raw.Status != "not_run" || raw.Reason != "no optional RAW fixture was supplied" {
		t.Fatalf("raw report = %+v", raw)
	}
	if got := fake.normalizationCount(); got != 6 {
		t.Fatalf("autorot count = %d, want 6", got)
	}
	if got := fake.operationCount("copy"); got != 2 {
		t.Fatalf("synthetic efficient-format copy count = %d, want 2", got)
	}
	for _, sequence := range fake.sharedTargetSequences() {
		if got, want := sequence, []string{"768", "2560"}; strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("target ordering = %v, want %v", got, want)
		}
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), root) || strings.Contains(string(encoded), "synthetic.jpg") || strings.Contains(string(encoded), "sha256") {
		t.Fatalf("cohort JSON leaked local input details: %s", encoded)
	}
	var text strings.Builder
	if err := WriteCohortText(&text, report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "Cohort: ok") || strings.Contains(text.String(), root) {
		t.Fatalf("cohort text = %q", text.String())
	}
}

func TestCohortFullScreenTargetAndPercentileContract(t *testing.T) {
	targets, err := cohortTargets(CohortTargetProfileRecommended, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{targets[0].name, targets[1].name, targets[2].name}; strings.Join(got, ",") != "catalogue_jpeg_768,browsing_avif_2560,full_screen_avif_1440" {
		t.Fatalf("targets = %v", got)
	}
	for _, test := range []struct {
		samples    []int64
		percentile int
		want       int64
	}{
		{[]int64{9, 1, 5, 3}, 50, 3},
		{[]int64{9, 1, 5, 3}, 95, 9},
		{[]int64{1, 2, 3}, 95, 3},
		{[]int64{0}, 50, 0},
		{nil, 50, 0},
	} {
		if got := nearestRankPercentile(test.samples, test.percentile); got != test.want {
			t.Errorf("nearestRankPercentile(%v, %d) = %d, want %d", test.samples, test.percentile, got, test.want)
		}
	}
}

func TestCohortBrowsingJPEGTargetsUseCurrentRecommendedRecipesAndFormat(t *testing.T) {
	targets, err := cohortTargets(CohortTargetProfileBrowsingJPEG, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 3 {
		t.Fatalf("browsing JPEG targets = %d, want 3", len(targets))
	}
	want := []struct {
		name, recipe  string
		width, height int
		fit           string
	}{
		{"catalogue_jpeg_768", "catalogue", 768, 768, "contain"},
		{"dense_jpeg_320", "dense", 320, 320, "cover"},
		{"micro_jpeg_96", "micro", 96, 96, "cover"},
	}
	for index, target := range targets {
		got, expected := target.target, want[index]
		if target.name != expected.name || got.Recipe.Key != expected.recipe || got.Recipe.Width != expected.width ||
			got.Recipe.Height != expected.height || got.Recipe.Fit != expected.fit || got.Recipe.AllowUpscale ||
			got.Format.Key != "jpeg" || got.Format.MediaType != "image/jpeg" || got.Format.Extension != "jpg" ||
			got.Format.Quality != 88 || got.Format.Effort != nil || got.Format.Lossless || !got.Format.Progressive {
			t.Errorf("target %d = %+v / %+v", index, target, got)
		}
	}
	if _, err := cohortTargets("unexpected-profile", false); err == nil {
		t.Fatal("invalid target profile was accepted")
	}
	if _, err := cohortTargets(CohortTargetProfileBrowsingJPEG, true); err == nil {
		t.Fatal("browsing JPEG accepted an optional lightbox target")
	}
}

func TestProbeCohortBrowsingJPEGSharesSourceWorkAcrossThreeTargets(t *testing.T) {
	root := t.TempDir()
	profilePath := writeCohortTestICCProfile(t, root)
	fixturePath := filepath.Join(root, "fixture.png")
	if err := writeProbePNG(fixturePath); err != nil {
		t.Fatal(err)
	}
	bytes, digest, err := cohortFileDigest(context.Background(), fixturePath, cohortMaximumSourceBytes)
	if err != nil {
		t.Fatal(err)
	}
	fixture := cohortFixture{class: "png", format: "png", path: fixturePath, bytes: bytes, sha256: digest, width: cohortFixtureWidth, height: cohortFixtureHeight, image: imageformat.FormatPNG}
	targets, err := cohortTargets(CohortTargetProfileBrowsingJPEG, false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &cohortFakeRunner{}
	report := qualifyCohortFixture(context.Background(), DoctorOptions{VIPSCommand: "test-vips", ICCProfile: profilePath}, newMeasuredCommandRunner(fake), root, fixture, targets, 2)
	if report.Status != "ok" || report.SampleCount != 2 || report.SourceCopyCount != 2 || report.DecodeNormalizationCommandCount != 2 || report.TargetCount != 6 {
		t.Fatalf("browsing JPEG source report = %+v", report)
	}
	if got, want := fake.normalizationCount(), 2; got != want {
		t.Fatalf("original normalization count = %d, want %d", got, want)
	}
	for _, sequence := range fake.sharedTargetSequences() {
		if got, want := strings.Join(sequence, ","), "768,320,96"; got != want {
			t.Errorf("shared target sequence = %s, want %s", got, want)
		}
	}
}

func TestProbeCohortRejectsUnsafeTargetProfilesBeforeNativeWork(t *testing.T) {
	root := t.TempDir()
	privatePath := filepath.Join(root, "private-input.nef")
	secretProfile := "private-profile-value"
	for _, test := range []struct {
		options       DoctorOptions
		targetProfile string
	}{
		{DoctorOptions{CohortTargetProfile: secretProfile, CohortRawFixture: privatePath}, CohortTargetProfileRecommended},
		{DoctorOptions{CohortTargetProfile: CohortTargetProfileBrowsingJPEG, CohortIncludeLightbox: true, CohortRawFixture: privatePath}, CohortTargetProfileBrowsingJPEG},
	} {
		fake := &cohortFakeRunner{}
		report := probeCohort(context.Background(), test.options, newMeasuredCommandRunner(fake), expectedVIPSVersion, root)
		if report.Healthy() || report.Status != "error" || report.Version != cohortEvidenceVersion || report.TargetProfile != test.targetProfile || fake.invocationCount() != 0 {
			t.Fatalf("invalid cohort report = %+v; calls=%+v", report, fake.calls)
		}
		encoded, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), secretProfile) || strings.Contains(string(encoded), privatePath) {
			t.Fatalf("invalid cohort report leaked input: %s", encoded)
		}
		for _, source := range report.Sources {
			if source.Status != "not_run" {
				t.Fatalf("invalid cohort source ran: %+v", source)
			}
		}
	}
	apiFake := &cohortFakeRunner{}
	apiReport := probeCodecsWithCohortRunner(
		context.Background(),
		DoctorOptions{Suite: DoctorSuiteCohort, CohortTargetProfile: secretProfile},
		apiFake,
		newMeasuredCommandRunner(apiFake),
		time.Now,
	)
	encoded, err := json.Marshal(apiReport)
	if err != nil {
		t.Fatal(err)
	}
	if apiReport.Healthy() || apiReport.Cohort == nil || apiFake.invocationCount() != 0 ||
		strings.Contains(string(encoded), secretProfile) || strings.Contains(string(encoded), privatePath) {
		t.Fatalf("invalid API cohort report = %+v; calls=%+v", apiReport, apiFake.calls)
	}
	probeFake := &cohortFakeRunner{}
	probeReport := probeCodecs(
		context.Background(),
		DoctorOptions{Suite: DoctorSuiteCohort, CohortTargetProfile: secretProfile, VIPSConcurrency: 1},
		probeFake,
		time.Now,
	)
	if probeReport.Healthy() || probeFake.invocationCount() != 0 {
		t.Fatalf("invalid probe cohort ran native work: %+v; calls=%+v", probeReport, probeFake.calls)
	}
	if !ValidCohortTargetProfile("") || !ValidCohortTargetProfile(CohortTargetProfileRecommended) ||
		!ValidCohortTargetProfile(CohortTargetProfileBrowsingJPEG) || ValidCohortTargetProfile(secretProfile) {
		t.Fatal("cohort target profile validator accepted the wrong values")
	}
}

func TestCohortBigTIFFInlinesBitsPerSample(t *testing.T) {
	header, err := cohortTIFFHeader(true, 4000, 3000, 4000*3000*3)
	if err != nil {
		t.Fatal(err)
	}
	if len(header) != 256 {
		t.Fatalf("BigTIFF pixel offset = %d, want 256", len(header))
	}
	const bitsEntryOffset = 16 + 8 + 2*20
	if tag := binary.LittleEndian.Uint16(header[bitsEntryOffset:]); tag != 258 {
		t.Fatalf("BigTIFF entry tag = %d, want 258", tag)
	}
	if typeID := binary.LittleEndian.Uint16(header[bitsEntryOffset+2:]); typeID != 3 {
		t.Fatalf("BigTIFF BitsPerSample type = %d, want SHORT", typeID)
	}
	if count := binary.LittleEndian.Uint64(header[bitsEntryOffset+4:]); count != 3 {
		t.Fatalf("BigTIFF BitsPerSample count = %d, want 3", count)
	}
	value := header[bitsEntryOffset+12 : bitsEntryOffset+20]
	if got := []uint16{
		binary.LittleEndian.Uint16(value[0:2]),
		binary.LittleEndian.Uint16(value[2:4]),
		binary.LittleEndian.Uint16(value[4:6]),
	}; got[0] != 8 || got[1] != 8 || got[2] != 8 || value[6] != 0 || value[7] != 0 {
		t.Fatalf("BigTIFF inline BitsPerSample = %v (%x), want [8 8 8]", got, value)
	}
}

func TestCohortRawFixtureValidationRejectsUnsafeInputsWithoutPathLeakage(t *testing.T) {
	root := t.TempDir()
	regular := filepath.Join(root, "fixture.nef")
	if err := os.WriteFile(regular, []byte("raw-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	tooLarge := filepath.Join(root, "large.nef")
	if err := os.WriteFile(tooLarge, []byte("raw-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "directory.nef")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		path string
	}{
		{"relative", "fixture.nef"},
		{"unsupported extension", filepath.Join(root, "fixture.raw")},
		{"directory", directory},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, _, err := validateCohortRawFixture(context.Background(), test.path)
			if err == nil {
				t.Fatal("validateCohortRawFixture() error = nil")
			}
			if strings.Contains(err.Error(), root) || strings.Contains(safeCohortRawError(err), root) {
				t.Fatalf("RAW rejection leaked path: %q / %q", err, safeCohortRawError(err))
			}
		})
	}
	if _, _, _, err := validateCohortRawFixture(context.Background(), tooLarge); err != nil {
		t.Fatalf("ordinary bounded RAW fixture rejected: %v", err)
	}
	if _, _, _, err := validateCohortRawFixture(context.Background(), filepath.Join(root, "missing.nef")); err == nil {
		t.Fatal("missing RAW fixture was accepted")
	}

	largeInfo, err := os.Stat(tooLarge)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(tooLarge, cohortMaximumSourceBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := validateCohortRawFixture(context.Background(), tooLarge); err == nil || !strings.Contains(safeCohortRawError(err), "exceeds") {
		t.Fatalf("oversized RAW fixture error = %v / %q", err, safeCohortRawError(err))
	}
	if largeInfo.Size() < 1 {
		t.Fatal("test fixture was unexpectedly empty")
	}
}

func TestProbeCohortCleanupAndCancellation(t *testing.T) {
	root := t.TempDir()
	fixturePath := filepath.Join(root, "fixture.png")
	if err := writeProbePNG(fixturePath); err != nil {
		t.Fatal(err)
	}
	bytes, digest, err := cohortFileDigest(context.Background(), fixturePath, cohortMaximumSourceBytes)
	if err != nil {
		t.Fatal(err)
	}
	fixture := cohortFixture{class: "png", format: "png", path: fixturePath, bytes: bytes, sha256: digest, width: cohortFixtureWidth, height: cohortFixtureHeight, image: imageformat.FormatPNG}
	targets, err := cohortTargets(CohortTargetProfileRecommended, false)
	if err != nil {
		t.Fatal(err)
	}
	fake := &cohortFakeRunner{failOperation: "thumbnail"}
	profilePath := writeCohortTestICCProfile(t, root)
	report := qualifyCohortFixture(context.Background(), DoctorOptions{VIPSCommand: "test-vips", ICCProfile: profilePath}, newMeasuredCommandRunner(fake), root, fixture, targets, 1)
	if report.Status != "error" || report.Reason == "" {
		t.Fatalf("failure report = %+v", report)
	}
	entries, err := os.ReadDir(filepath.Join(root, "derivatives"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("derivative temporary entries remain: %v", entries)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := probeCohort(ctx, DoctorOptions{CohortIterations: 1}, newMeasuredCommandRunner(&cohortFakeRunner{}), expectedVIPSVersion, t.TempDir())
	if cancelled.Healthy() || len(cancelled.Sources) != 7 {
		t.Fatalf("cancelled cohort = %+v", cancelled)
	}
	for _, source := range cancelled.Sources {
		if source.Status != "not_run" {
			t.Errorf("cancelled source = %+v", source)
		}
	}
}

func TestCohortConfiguredInvalidICCProfileFailsClosed(t *testing.T) {
	root := t.TempDir()
	malformedProfile := filepath.Join(root, "malformed.icc")
	if err := os.WriteFile(malformedProfile, []byte("invalid ICC profile"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Profile resolution happens before source decoding. A tiny real input
	// exercises the closed boundary without generating two full 12MP cohorts.
	fixturePath := filepath.Join(root, "fixture.png")
	if err := writeProbePNG(fixturePath); err != nil {
		t.Fatal(err)
	}
	bytes, digest, err := cohortFileDigest(context.Background(), fixturePath, cohortMaximumSourceBytes)
	if err != nil {
		t.Fatal(err)
	}
	fixture := cohortFixture{class: "png", format: "png", path: fixturePath, bytes: bytes, sha256: digest, width: 16, height: 12, image: imageformat.FormatPNG}
	targets, err := cohortTargets(CohortTargetProfileRecommended, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		profilePath string
	}{
		{name: "missing", profilePath: filepath.Join(root, "missing.icc")},
		{name: "malformed", profilePath: malformedProfile},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			fake := &cohortFakeRunner{}
			report := qualifyCohortFixture(
				context.Background(), DoctorOptions{VIPSCommand: "test-vips", ICCProfile: test.profilePath},
				newMeasuredCommandRunner(fake), workspace, fixture, targets, 1,
			)
			if report.Status != "error" || report.Reason != "cohort derivative transformer is unavailable" {
				t.Fatalf("configured ICC failure was not closed: %+v", report)
			}
			if got := fake.normalizationCount(); got != 0 {
				t.Fatalf("invalid configured ICC reached image qualification: autorot count = %d", got)
			}
			encoded, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), root) || strings.Contains(string(encoded), test.profilePath) {
				t.Fatalf("configured ICC failure leaked path: %s", encoded)
			}
		})
	}
}

func TestCohortDoctorReportOmitsCohortForQuickAndRelease(t *testing.T) {
	for _, suite := range []string{DoctorSuiteQuick, DoctorSuiteRelease} {
		report := probeCodecs(context.Background(), DoctorOptions{Suite: suite, LibRawCapabilitiesCommand: "test-libraw-capabilities"}, fakeVIPSRunner{}, time.Now)
		if report.Cohort != nil {
			t.Fatalf("%s suite unexpectedly has cohort: %+v", suite, report.Cohort)
		}
		encoded, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), `"cohort"`) {
			t.Fatalf("%s JSON changed: %s", suite, encoded)
		}
	}
}

func TestCohortDoctorFailureDoesNotLeakConfiguredCommandPath(t *testing.T) {
	secretCommand := "/private/operator/media/carlina-vips"
	report := probeCodecsWithCohortRunner(
		context.Background(),
		DoctorOptions{Suite: DoctorSuiteCohort, VIPSCommand: secretCommand},
		missingVIPSRunner{}, newMeasuredCommandRunner(missingVIPSRunner{}), time.Now,
	)
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if report.Tool.Command != "libvips" || strings.Contains(string(encoded), secretCommand) || strings.Contains(report.Tool.Message, secretCommand) {
		t.Fatalf("cohort tool failure leaked command path: %+v / %s", report, encoded)
	}
}

func TestCohortDoctorUsesTruthfulSeparateRawStatus(t *testing.T) {
	root := t.TempDir()
	profilePath := writeCohortTestICCProfile(t, root)
	report := probeCodecsWithCohortRunner(
		context.Background(),
		DoctorOptions{Suite: DoctorSuiteCohort, VIPSCommand: "test-vips", ICCProfile: profilePath, CohortIterations: 1},
		fakeVIPSRunner{}, newMeasuredCommandRunner(&cohortFakeRunner{}), time.Now,
	)
	if !report.Healthy() || report.LibRaw.Status != "not_run" || report.LibRaw.Message != "cohort suite reports optional RAW qualification separately" {
		t.Fatalf("cohort status=%s report=%+v LibRaw=%+v", report.Status, report.Cohort, report.LibRaw)
	}
	var output strings.Builder
	if err := WriteDoctorText(&output, report); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "libvips version was not accepted") || !strings.Contains(output.String(), "optional RAW qualification separately") {
		t.Fatalf("cohort text has contradictory RAW status: %q", output.String())
	}
}

func TestCohortUnsafeRawReportDoesNotLeakPathOrFilename(t *testing.T) {
	root := t.TempDir()
	secretRaw := filepath.Join(root, "private-camera-file.raw")
	report := probeCohort(
		context.Background(),
		DoctorOptions{VIPSCommand: "test-vips", CohortIterations: 1, CohortRawFixture: secretRaw},
		newMeasuredCommandRunner(&cohortFakeRunner{}), expectedVIPSVersion, root,
	)
	if report.Healthy() || len(report.Sources) != 7 || report.Sources[6].Status != "error" {
		t.Fatalf("unsafe RAW report = %+v", report)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), root) || strings.Contains(string(encoded), filepath.Base(secretRaw)) {
		t.Fatalf("unsafe RAW report leaked input identity: %s", encoded)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unsafe RAW input reached fixture qualification: %v", entries)
	}
}

func TestProbeCohortRejectsUndecodableAndMultiPageRawBeforeSyntheticQualification(t *testing.T) {
	for _, test := range []struct {
		name          string
		headerFields  map[string]string
		failOperation string
	}{
		{name: "undecodable", failOperation: "avg"},
		{name: "multipage", headerFields: map[string]string{"n-pages": "2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			rawPath := filepath.Join(root, "private-camera-sample.NEF")
			if err := os.WriteFile(rawPath, []byte("not a camera file"), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := &cohortFakeRunner{headerFields: test.headerFields, failOperation: test.failOperation}
			report := probeCohort(
				context.Background(),
				DoctorOptions{VIPSCommand: "test-vips", LibRawCapabilitiesCommand: "test-libraw", CohortIterations: 1, CohortRawFixture: rawPath},
				newMeasuredCommandRunner(fake), expectedVIPSVersion, root,
			)
			if report.Healthy() || len(report.Sources) != 7 || report.Sources[6].Status != "error" {
				t.Fatalf("unsafe RAW report = %+v", report)
			}
			for _, source := range report.Sources[:6] {
				if source.Status != "not_run" || source.Reason != "optional RAW fixture was rejected" {
					t.Errorf("synthetic source was qualified after raw rejection: %+v", source)
				}
			}
			encoded, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), root) || strings.Contains(string(encoded), filepath.Base(rawPath)) {
				t.Fatalf("RAW rejection leaked input identity: %s", encoded)
			}
			if _, err := os.Stat(filepath.Join(root, "fixtures")); !os.IsNotExist(err) {
				t.Fatalf("synthetic fixtures were prepared after RAW rejection: %v", err)
			}
		})
	}
}

func TestProbeCohortAuthorizedRawReportsOnlySafeFacts(t *testing.T) {
	root := t.TempDir()
	profilePath := writeCohortTestICCProfile(t, root)
	rawPath := filepath.Join(root, "private-camera-sample.NEF")
	rawBytes := []byte("authorized raw fixture")
	if err := os.WriteFile(rawPath, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	report := probeCohort(
		context.Background(),
		DoctorOptions{VIPSCommand: "test-vips", LibRawCapabilitiesCommand: "test-libraw", ICCProfile: profilePath, CohortIterations: 1, CohortRawFixture: rawPath},
		newMeasuredCommandRunner(&cohortFakeRunner{headerFields: map[string]string{
			"width": "4000", "height": "3000", "n-pages": "1", "orientation": "1",
		}}),
		expectedVIPSVersion,
		root,
	)
	if !report.Healthy() {
		t.Fatalf("authorized RAW report = %+v", report)
	}
	raw := report.Sources[6]
	if raw.Class != "raw" || raw.Format != "nef" || raw.Status != "ok" || raw.Bytes != int64(len(rawBytes)) || raw.Width < 1 || raw.Height < 1 {
		t.Fatalf("authorized RAW facts = %+v", raw)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), root) || strings.Contains(string(encoded), filepath.Base(rawPath)) || strings.Contains(string(encoded), "sha256") {
		t.Fatalf("authorized RAW report leaked private input details: %s", encoded)
	}
}

type cohortCall struct {
	operation string
	width     string
}

type cohortFakeRunner struct {
	mu               sync.Mutex
	invocations      int
	calls            []cohortCall
	failOperation    string
	headerFields     map[string]string
	outputDimensions map[string][2]string
}

func (runner *cohortFakeRunner) Run(ctx context.Context, _ string, args ...string) ([]byte, error) {
	runner.mu.Lock()
	runner.invocations++
	runner.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) == 3 && args[0] == "--capture-metadata" {
		return rawCaptureTestJSON("absent", "", "absent", "", "absent", ""), nil
	}
	if len(args) == 1 && args[0] == "--version" {
		return []byte(expectedVIPSVersion + "\n"), nil
	}
	if len(args) == 7 && args[0] == "--image-facts-json-v1" {
		switch args[1] {
		case "header", "decode", "oriented-decode":
		default:
			return nil, errors.New("unexpected image facts mode")
		}
		width, height := 768, 768
		if strings.HasSuffix(args[6], "oriented.v") {
			width, height = 4000, 3000
		}
		runner.mu.Lock()
		outputDimensions, hasOutputDimensions := runner.outputDimensions[args[6]]
		runner.mu.Unlock()
		if hasOutputDimensions {
			var widthErr, heightErr error
			width, widthErr = strconv.Atoi(outputDimensions[0])
			height, heightErr = strconv.Atoi(outputDimensions[1])
			if widthErr != nil || heightErr != nil || width < 1 || height < 1 {
				return nil, errors.New("invalid synthetic output dimensions")
			}
		}
		return json.Marshal(map[string]any{
			"contract": "libvips-image-facts-v1", "encoder_version": "vips-8.18.5",
			"width": width, "height": height, "bands": 3, "pages": 1, "icc_profile": true,
		})
	}
	if len(args) >= 3 && args[0] == "-f" {
		field := args[1]
		if strings.HasSuffix(strings.ToLower(args[2]), "source.nef") {
			if value, ok := runner.headerFields[field]; ok {
				return []byte(value + "\n"), nil
			}
		}
		runner.mu.Lock()
		outputDimensions, hasOutputDimensions := runner.outputDimensions[args[2]]
		runner.mu.Unlock()
		if hasOutputDimensions {
			if field == "width" {
				return []byte(outputDimensions[0] + "\n"), nil
			}
			if field == "height" {
				return []byte(outputDimensions[1] + "\n"), nil
			}
		}
		switch field {
		case "width":
			if strings.HasSuffix(args[2], "oriented.v") {
				return []byte("4000\n"), nil
			}
			return []byte("768\n"), nil
		case "height":
			if strings.HasSuffix(args[2], "oriented.v") {
				return []byte("3000\n"), nil
			}
			return []byte("768\n"), nil
		case "bands":
			return []byte("3\n"), nil
		case "icc-profile-data":
			return []byte("profile\n"), nil
		case "n-pages", "orientation":
			return nil, errors.New("field not found")
		default:
			return []byte("srgb\n"), nil
		}
	}
	if len(args) == 4 && args[0] == "--inspection-json-v1" {
		fields := map[string]string{
			"width": "768", "height": "768", "bands": "3", "interpretation": "srgb",
		}
		if strings.HasSuffix(args[3], "oriented.v") {
			fields["width"], fields["height"] = "4000", "3000"
		}
		runner.mu.Lock()
		outputDimensions, hasOutputDimensions := runner.outputDimensions[args[3]]
		runner.mu.Unlock()
		if hasOutputDimensions {
			fields["width"], fields["height"] = outputDimensions[0], outputDimensions[1]
		}
		if strings.HasSuffix(strings.ToLower(args[3]), "source.nef") {
			for field, value := range runner.headerFields {
				fields[field] = value
			}
		}
		if args[1] == "raw" {
			delete(fields, fieldDateTimeOriginal)
			delete(fields, fieldOffsetTimeOriginal)
			delete(fields, fieldSubSecTimeOriginal)
		}
		return inspectionHeaderJSON(fields), nil
	}
	if len(args) == 0 {
		return nil, errors.New("unexpected helper invocation")
	}
	operation := args[0]
	width := ""
	if operation == "--jpeg-crop-render-json-v1" {
		if len(args) != 18 {
			return nil, errors.New("unexpected JPEG crop/render invocation")
		}
		width = args[9]
	}
	if operation == "thumbnail" && len(args) > 3 {
		width = args[3]
	}
	runner.mu.Lock()
	runner.calls = append(runner.calls, cohortCall{operation: operation, width: width})
	runner.mu.Unlock()
	if runner.failOperation == operation {
		return nil, errors.New("synthetic cohort failure")
	}
	switch operation {
	case "--jpeg-crop-render-json-v1":
		width, widthErr := strconv.Atoi(args[9])
		height, heightErr := strconv.Atoi(args[10])
		cropWidth, cropWidthErr := strconv.Atoi(args[7])
		cropHeight, cropHeightErr := strconv.Atoi(args[8])
		maximumBytes, bytesErr := strconv.ParseInt(args[14], 10, 64)
		if widthErr != nil || heightErr != nil || cropWidthErr != nil || cropHeightErr != nil || bytesErr != nil ||
			width < 1 || height < 1 || cropWidth < 1 || cropHeight < 1 || maximumBytes < int64(len("synthetic-output")) {
			return nil, errors.New("invalid JPEG crop/render bounds")
		}
		if args[11] == "0" {
			width, height = min(width, cropWidth), min(height, cropHeight)
		}
		if err := writeCohortFakeOutput(args[16]); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{
			"contract": "libvips-image-facts-v1", "encoder_version": "vips-8.18.5",
			"width": width, "height": height, "bands": 3, "pages": 1, "icc_profile": true,
		})
	case "copy":
		return nil, writeCohortFakeOutput(args[2])
	case "autorot":
		return nil, writeCohortFakeOutput(args[2])
	case "crop":
		return nil, writeCohortFakeOutput(args[2])
	case "thumbnail":
		if len(args) > 5 {
			path := strings.SplitN(args[2], "[", 2)[0]
			runner.mu.Lock()
			if runner.outputDimensions == nil {
				runner.outputDimensions = make(map[string][2]string)
			}
			runner.outputDimensions[path] = [2]string{args[3], args[5]}
			runner.mu.Unlock()
		}
		return nil, writeCohortFakeOutput(args[2])
	case "avg":
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected cohort operation %q", operation)
	}
}

func writeCohortFakeOutput(spec string) error {
	path := strings.SplitN(spec, "[", 2)[0]
	return os.WriteFile(path, []byte("synthetic-output"), 0o600)
}

func (runner *cohortFakeRunner) normalizationCount() int {
	return runner.operationCount("autorot")
}

func (runner *cohortFakeRunner) invocationCount() int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.invocations
}

func (runner *cohortFakeRunner) operationCount(operation string) int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	count := 0
	for _, call := range runner.calls {
		if call.operation == operation {
			count++
		}
	}
	return count
}

func (runner *cohortFakeRunner) sharedTargetSequences() [][]string {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	result := make([][]string, 0)
	var targets []string
	for _, call := range runner.calls {
		switch call.operation {
		case "autorot":
			if targets != nil {
				result = append(result, targets)
			}
			targets = []string{}
		case "thumbnail", "--jpeg-crop-render-json-v1":
			if targets != nil {
				targets = append(targets, call.width)
			}
		}
	}
	if targets != nil {
		result = append(result, targets)
	}
	return result
}
