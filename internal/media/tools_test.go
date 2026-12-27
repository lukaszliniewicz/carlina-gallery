package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindToolsLooksOnThePath(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"vips", "header", "libraw"} {
		writeTool(t, filepath.Join(directory, name), "exit 0")
	}
	t.Setenv("PATH", directory)

	tools, err := FindTools(Tools{VIPS: "vips", VIPSHeader: "header", LibRaw: filepath.Join(directory, "libraw"), ICCProfile: "/srgb.icc"})
	if err != nil {
		t.Fatal(err)
	}
	want := Tools{VIPS: filepath.Join(directory, "vips"), VIPSHeader: filepath.Join(directory, "header"),
		LibRaw: filepath.Join(directory, "libraw"), ICCProfile: "/srgb.icc"}
	if tools != want {
		t.Fatalf("FindTools() = %+v, want %+v", tools, want)
	}

	_, err = FindTools(Tools{VIPS: "vips", VIPSHeader: "no-header", LibRaw: ""})
	if err == nil || !strings.Contains(err.Error(), `"no-header"`) || !strings.Contains(err.Error(), `""`) || strings.Contains(err.Error(), `"vips"`) {
		t.Fatalf("FindTools() error = %v, want the two missing tools", err)
	}
}

func TestImageToolsDoNotSeeTheSettingsOfTheGallery(t *testing.T) {
	t.Setenv("CARLINA_DATABASE_URL", "private")
	output, err := execCommandRunner{}.Run(context.Background(), "/bin/sh", "-c", `echo "$LC_ALL $LANG $PATH [$CARLINA_DATABASE_URL]"`)
	if err != nil || string(output) != "C C /usr/bin:/bin []\n" {
		t.Fatalf("environment = %q, %v", output, err)
	}
}

func TestCheckVIPSHeaderWantsTheAnswersOfThisVersion(t *testing.T) {
	helper := func(inspection, facts, render string) string {
		return `case "$1" in
--inspection-contract) ` + inspection + ` ;;
--image-facts-contract) ` + facts + ` ;;
--jpeg-crop-render-contract) ` + render + ` ;;
esac`
	}
	const inspection, facts, render = "echo libvips-inspection-header-v1", "echo libvips-image-facts-v1", "echo libvips-jpeg-crop-render-v1"
	for _, test := range []struct{ name, script, want string }{
		{"works", helper(inspection, facts, render), ""},
		{"does not start", "exit 1", "does not start"},
		{"old inspection", helper("echo libvips-inspection-header-v0", facts, render), "--inspection-contract"},
		{"old facts", helper(inspection, "echo libvips-image-facts-v0", render), "--image-facts-contract"},
		{"old rendering", helper(inspection, facts, "echo libvips-jpeg-crop-render-v0"), "--jpeg-crop-render-contract"},
		{"more than the answer", helper(inspection+"; echo extra", facts, render), "--inspection-contract"},
		{"no answer", helper(inspection, facts, "true"), "--jpeg-crop-render-contract"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := filepath.Join(t.TempDir(), "header")
			writeTool(t, command, test.script)
			err := checkVIPSHeader(context.Background(), command)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("checkVIPSHeader() error = %v, want %q", err, test.want)
			}
		})
	}

	command := filepath.Join(t.TempDir(), "header")
	writeTool(t, command, "exec sleep 5")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := checkVIPSHeader(ctx, command); err == nil || !strings.Contains(err.Error(), "in time") {
		t.Fatalf("checkVIPSHeader() error = %v, want a timeout", err)
	}
}

func TestDoctorReportNamesEverythingThatDoesNotWork(t *testing.T) {
	healthy := func() DoctorReport {
		return DoctorReport{
			Tool:   ToolProbe{Status: "ok"},
			LibRaw: LibRawProbe{Status: "ok", CaptureMetadataContract: RawCaptureMetadataContract},
			Codecs: []CodecProbe{{Name: "jpeg", Status: "ok"}, {Name: "avif", Status: "ok"}},
		}
	}
	if err := healthy().problems(); err != nil {
		t.Fatalf("problems() = %v, want none", err)
	}

	report := healthy()
	report.Codecs[1] = CodecProbe{Name: "avif", Status: "error", Message: "no encoder"}
	report.LibRaw.CaptureMetadataContract = ""
	if err := report.problems(); err == nil || err.Error() != "RAW photos: the LibRaw helper belongs to another version of the gallery\navif: no encoder" {
		t.Fatalf("problems() = %v", err)
	}

	report.LibRaw = LibRawProbe{Status: "error", Message: "no RAW support"}
	if err := report.problems(); err == nil || err.Error() != "RAW photos: no RAW support\navif: no encoder" {
		t.Fatalf("problems() = %v", err)
	}

	report.Tool = ToolProbe{Status: "error", Message: "libvips does not start"}
	if err := report.problems(); err == nil || err.Error() != "libvips does not start" {
		t.Fatalf("problems() = %v, want only the first cause", err)
	}
}

func writeTool(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}
