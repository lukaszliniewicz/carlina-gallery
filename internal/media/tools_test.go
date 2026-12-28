package media

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindToolsLooksOnThePath(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"vips", "header", "libraw", "pictures", "faces"} {
		writeTool(t, filepath.Join(directory, name), "exit 0")
	}
	t.Setenv("PATH", directory)

	tools, err := FindTools(Tools{VIPS: "vips", VIPSHeader: "header", LibRaw: filepath.Join(directory, "libraw"),
		Pictures: "pictures", Faces: "faces", ICCProfile: "/srgb.icc"})
	if err != nil {
		t.Fatal(err)
	}
	want := Tools{VIPS: filepath.Join(directory, "vips"), VIPSHeader: filepath.Join(directory, "header"),
		LibRaw: filepath.Join(directory, "libraw"), Pictures: filepath.Join(directory, "pictures"),
		Faces: filepath.Join(directory, "faces"), ICCProfile: "/srgb.icc"}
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

func TestCheckVIPSHeaderWantsTheAnswerOfThisVersion(t *testing.T) {
	helper := func(answer string) string { return `[ "$1" = --inspection-contract ] && ` + answer }
	const answer, otherVersion = "echo libvips-inspection-header-v2", "another version"
	for _, test := range []struct{ name, script, want string }{
		{"works", helper(answer), ""},
		{"does not start", "exit 1", "does not start"},
		{"old answer", helper("echo libvips-inspection-header-v0"), otherVersion},
		{"more than the answer", helper(answer + "; echo extra"), otherVersion},
		{"no answer", helper("true"), otherVersion},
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

func TestAProgramThatWasNotStarted(t *testing.T) {
	t.Parallel()
	status := func(script string) error { return exec.Command("/bin/sh", "-c", script).Run() }
	const words = "carlina-confine: /usr/local/bin/vips: No such file or directory\n"
	for _, test := range []struct {
		name   string
		err    error
		output string
		want   bool
	}{
		{"missing", exec.Command("carlina-no-such-program").Run(), "", true},
		{"refused", status("exit 125"), words, true},
		{"the same status from the program", status("exit 125"), "the photo is damaged", false},
		{"failed", status("exit 1"), words, false},
		{"worked", nil, "", false},
	} {
		if got := notStarted(test.err, []byte(test.output)); got != test.want {
			t.Errorf("%s: notStarted() = %v for %v", test.name, got, test.err)
		}
	}
}
