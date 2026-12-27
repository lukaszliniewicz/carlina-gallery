package database

import (
	"strings"
	"testing"
	"time"
)

func TestWriteDoctorText(t *testing.T) {
	t.Parallel()

	report := DoctorReport{
		Status:    "ok",
		CheckedAt: time.Now(),
		Server: ServerReport{
			Version: "16.14", Database: "carlina_gallery", User: "nc-gallery",
		},
		Extensions: []ExtensionReport{
			{Name: "vector", Version: "0.6.0", Status: "ok"},
			{Name: "postgis", Version: "3.4.2", Status: "ok"},
		},
		Probes: []CapabilityProbe{{Name: "vector_distance", Status: "ok"}},
		Schema: SchemaReport{Status: "ok", CurrentVersion: 1, LatestVersion: 1},
	}
	var output strings.Builder
	if err := WriteDoctorText(&output, report); err != nil {
		t.Fatalf("WriteDoctorText() error = %v", err)
	}
	for _, expected := range []string{
		"Database doctor: ok",
		"PostgreSQL: 16.14",
		"vector: ok (0.6.0)",
		"schema: ok (version 1)",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("output %q does not contain %q", output.String(), expected)
		}
	}
}
