package media

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Tools are the programs that read photos and write previews.
type Tools struct {
	VIPS       string
	VIPSHeader string
	LibRaw     string
	Pictures   string
	Faces      string
	// FaceModel is the file with the model that finds faces, and SFaceModel the one
	// that tells them apart.
	FaceModel  string
	SFaceModel string
	// ICCProfile is the sRGB profile to use. When it is empty, the profile of the
	// system is used.
	ICCProfile string
}

// FindTools returns the same tools with absolute paths. Names without a folder
// are looked up on the PATH.
func FindTools(tools Tools) (Tools, error) {
	var missing []error
	for _, command := range []*string{&tools.VIPS, &tools.VIPSHeader, &tools.LibRaw, &tools.Pictures, &tools.Faces} {
		found, err := exec.LookPath(*command)
		if err == nil {
			found, err = filepath.Abs(found)
		}
		if err != nil {
			missing = append(missing, fmt.Errorf("the image tool %q was not found", *command))
			continue
		}
		*command = found
	}
	if len(missing) != 0 {
		return Tools{}, errors.Join(missing...)
	}
	return tools, nil
}

// Check runs the tools on small images and reads the result back. The error names
// everything that does not work.
func (tools Tools) Check(ctx context.Context, concurrency int, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	report := ProbeCodecs(ctx, DoctorOptions{
		VIPSCommand: tools.VIPS, LibRawCapabilitiesCommand: tools.LibRaw,
		VIPSConcurrency: concurrency, Suite: DoctorSuiteQuick, Timeout: timeout,
	})
	_, unconfined := Confinement(ctx)
	return errors.Join(unconfined, checkVIPSHeader(ctx, tools.VIPSHeader), report.problems())
}

// checkVIPSHeader asks the helper for the format of its answers, which must be the
// one that this version of the gallery reads.
func checkVIPSHeader(ctx context.Context, command string) error {
	output, err := execCommandRunner{}.Run(ctx, command, "--inspection-contract")
	if ctx.Err() != nil {
		return fmt.Errorf("%s did not answer in time", filepath.Base(command))
	}
	if err != nil {
		return fmt.Errorf("%s does not start: %w", filepath.Base(command), err)
	}
	if string(output) != vipsInspectionHeaderContract+"\n" {
		return fmt.Errorf("%s belongs to another version of the gallery", filepath.Base(command))
	}
	return nil
}

// problems is nil when everything in the report works.
func (report DoctorReport) problems() error {
	if report.Tool.Status != "ok" {
		return errors.New(report.Tool.Message)
	}
	var found []error
	if report.LibRaw.Status != "ok" {
		found = append(found, fmt.Errorf("RAW photos: %s", report.LibRaw.Message))
	} else if report.LibRaw.CaptureMetadataContract != RawCaptureMetadataContract {
		found = append(found, errors.New("RAW photos: the LibRaw helper belongs to another version of the gallery"))
	}
	for _, codec := range report.Codecs {
		if codec.Status != "ok" {
			found = append(found, fmt.Errorf("%s: %s", codec.Name, strings.TrimSpace(codec.Message)))
		}
	}
	return errors.Join(found...)
}
