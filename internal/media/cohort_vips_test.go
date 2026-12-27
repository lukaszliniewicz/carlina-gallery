package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// TestCohortTIFFFixturesWithConfiguredVIPS is deliberately opt-in: it proves
// the deterministic classic/BigTIFF writers against an installed native stack
// without making ordinary unit tests depend on libvips.
func TestCohortTIFFFixturesWithConfiguredVIPS(t *testing.T) {
	vipsCommand := strings.TrimSpace(os.Getenv("CARLINA_COHORT_TEST_VIPS"))
	if vipsCommand == "" {
		t.Skip("CARLINA_COHORT_TEST_VIPS is not set")
	}
	vipsHeaderCommand := strings.TrimSpace(os.Getenv("CARLINA_COHORT_TEST_VIPSHEADER"))
	if vipsHeaderCommand == "" {
		vipsHeaderCommand = cohortVIPSHeaderCommand(vipsCommand)
	}
	root := t.TempDir()
	for _, fixture := range []struct {
		name string
		big  bool
	}{
		{"classic", false},
		{"big", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			path := filepath.Join(root, fixture.name+".tif")
			if err := writeCohortTIFF(context.Background(), path, fixture.big, cohortFixtureWidth, cohortFixtureHeight); err != nil {
				t.Fatal(err)
			}
			bytes, digest, err := cohortFileDigest(context.Background(), path, cohortMaximumSourceBytes)
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			inspector, err := NewVIPSInspector(InspectionOptions{
				VIPSCommand: vipsCommand, VIPSHeaderCommand: vipsHeaderCommand,
				MaximumBytes: cohortMaximumSourceBytes, TemporaryRoot: filepath.Join(root, "inspection"),
			})
			if err != nil {
				t.Fatal(err)
			}
			inspection, err := inspector.Inspect(context.Background(), InspectionSource{
				Reader: file, Bytes: bytes, SHA256: digest, Format: imageformat.FormatTIFF,
			})
			if err != nil || inspection.Width != cohortFixtureWidth || inspection.Height != cohortFixtureHeight {
				t.Fatalf("TIFF inspection = %+v, %v", inspection, err)
			}
		})
	}
}
