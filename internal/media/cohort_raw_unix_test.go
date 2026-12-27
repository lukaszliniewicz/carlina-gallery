//go:build unix

package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestValidateCohortRawFixtureRejectsSymlinkAndSpecialFile(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.nef")
	if err := os.WriteFile(target, []byte("raw-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(root, "linked.nef")
	if err := os.Symlink(target, symlink); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	pipe := filepath.Join(root, "special.nef")
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("FIFO fixture unavailable: %v", err)
	}
	for _, path := range []string{symlink, pipe} {
		_, _, _, err := validateCohortRawFixture(context.Background(), path)
		if err == nil {
			t.Fatalf("validateCohortRawFixture(%q) error = nil", path)
		}
		if strings.Contains(err.Error(), root) || strings.Contains(safeCohortRawError(err), root) {
			t.Fatalf("RAW rejection leaked path: %q / %q", err, safeCohortRawError(err))
		}
	}
}

func TestPreparedCohortRawUsesPrivateImmutableCopy(t *testing.T) {
	root := t.TempDir()
	rawPath := filepath.Join(root, "camera.nef")
	contents := []byte("authorized raw fixture")
	if err := os.WriteFile(rawPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "cohort")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := newMeasuredCommandRunner(&cohortFakeRunner{headerFields: map[string]string{
		"width": "4000", "height": "3000", "n-pages": "1", "orientation": "1",
	}})
	fixture, problem := prepareCohortRawFixture(context.Background(), DoctorOptions{
		VIPSCommand: "test-vips", LibRawCapabilitiesCommand: "test-libraw", CohortRawFixture: rawPath,
	}, runner, workspace)
	if problem != "" {
		t.Fatalf("prepareCohortRawFixture() problem = %q", problem)
	}
	if fixture.path == rawPath || filepath.Dir(fixture.path) != workspace {
		t.Fatalf("prepared RAW path = %q", fixture.path)
	}
	if err := os.Remove(rawPath); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(rawPath, 0o600); err != nil {
		t.Skipf("FIFO replacement unavailable: %v", err)
	}
	got, err := os.ReadFile(fixture.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(contents) {
		t.Fatalf("private RAW copy = %q", got)
	}
	targets, err := cohortTargets(CohortTargetProfileRecommended, false)
	if err != nil {
		t.Fatal(err)
	}
	profilePath := writeCohortTestICCProfile(t, root)
	report := qualifyCohortFixture(context.Background(), DoctorOptions{VIPSCommand: "test-vips", ICCProfile: profilePath}, runner, workspace, fixture, targets, 1)
	if report.Status != "ok" {
		t.Fatalf("qualification after source replacement = %+v", report)
	}
}
