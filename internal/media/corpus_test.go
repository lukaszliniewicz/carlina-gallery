package media

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/iccprofile"
)

func TestValidateICCProfile(t *testing.T) {
	t.Parallel()

	profile := testICCProfile()
	validated, err := iccprofile.Validate(append(profile, []byte("ignored trailing bytes")...))
	if err != nil {
		t.Fatalf("iccprofile.Validate() error = %v", err)
	}
	if !bytes.Equal(validated, profile) {
		t.Fatalf("validated profile length = %d, want %d", len(validated), len(profile))
	}

	tests := [][]byte{
		make([]byte, 127),
		func() []byte { value := testICCProfile(); binary.BigEndian.PutUint32(value[:4], 127); return value }(),
		func() []byte { value := testICCProfile(); copy(value[36:40], "nope"); return value }(),
	}
	for index, invalid := range tests {
		if _, err := iccprofile.Validate(invalid); err == nil {
			t.Errorf("iccprofile.Validate(invalid %d) error = nil", index)
		}
	}
}

func TestResolveConfiguredICCProfile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "fixture.icc")
	if err := os.WriteFile(path, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	resolved, report := resolveICCProfile(path)
	if resolved != path || report.Status != "ok" || report.Source != "configured" || report.Bytes != 128 || len(report.SHA256) != 64 {
		t.Fatalf("resolveICCProfile() = %q, %+v", resolved, report)
	}
}

func TestParsePNGICC(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	path := filepath.Join(directory, "base.png")
	if err := writeProbePNG(path); err != nil {
		t.Fatalf("writeProbePNG() error = %v", err)
	}
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read base PNG: %v", err)
	}
	profile := testICCProfile()
	withProfile := insertICCChunk(t, base, profile)
	decoded, err := parsePNGICC(withProfile)
	if err != nil {
		t.Fatalf("parsePNGICC() error = %v", err)
	}
	if !bytes.Equal(decoded, profile) {
		t.Fatalf("decoded profile length = %d, want %d", len(decoded), len(profile))
	}

	corrupt := append([]byte(nil), withProfile...)
	corrupt[40] ^= 0x40
	if _, err := parsePNGICC(corrupt); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("parsePNGICC(corrupt) error = %v", err)
	}
}

func TestInjectEXIFOrientation(t *testing.T) {
	t.Parallel()

	jpegData := []byte{0xff, 0xd8, 0xff, 0xd9}
	encoded, err := injectEXIFOrientation(jpegData, 6)
	if err != nil {
		t.Fatalf("injectEXIFOrientation() error = %v", err)
	}
	if len(encoded) < 38 || !bytes.Equal(encoded[:4], []byte{0xff, 0xd8, 0xff, 0xe1}) ||
		!bytes.Equal(encoded[6:12], []byte{'E', 'x', 'i', 'f', 0, 0}) {
		t.Fatalf("encoded EXIF prefix = %x", encoded)
	}
	if encoded[30] != 6 || encoded[31] != 0 {
		t.Fatalf("encoded orientation bytes = %x %x", encoded[30], encoded[31])
	}
	if _, err := injectEXIFOrientation(jpegData, 9); err == nil {
		t.Fatal("injectEXIFOrientation(9) error = nil")
	}
}

func TestAlphaSamples(t *testing.T) {
	t.Parallel()

	fixture := image.NewNRGBA(image.Rect(0, 0, 32, 24))
	for y := range 24 {
		for x := range 32 {
			alpha := uint8(0)
			if x >= 11 && x < 22 {
				alpha = 128
			} else if x >= 22 {
				alpha = 255
			}
			fixture.SetNRGBA(x, y, color.NRGBA{A: alpha})
		}
	}
	if got := alphaSamples(fixture); len(got) != 3 || got[0] != 0 || got[1] != 128 || got[2] != 255 {
		t.Fatalf("alphaSamples() = %v", got)
	}
}

func TestProbeCodecsRejectsUnknownSuite(t *testing.T) {
	t.Parallel()

	report := probeCodecs(
		context.Background(),
		DoctorOptions{Suite: "enormous", Timeout: time.Second},
		fakeVIPSRunner{},
		time.Now,
	)
	if report.Healthy() || report.Suite != "enormous" || !strings.Contains(report.Tool.Message, "unsupported") {
		t.Fatalf("report = %+v", report)
	}
}

func testICCProfile() []byte {
	profile := make([]byte, 128)
	binary.BigEndian.PutUint32(profile[:4], uint32(len(profile)))
	copy(profile[36:40], "acsp")
	return profile
}

func insertICCChunk(t *testing.T, source, profile []byte) []byte {
	t.Helper()
	if len(source) < 33 {
		t.Fatal("source PNG is too short")
	}
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write(profile); err != nil {
		t.Fatalf("compress profile: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close profile compressor: %v", err)
	}
	chunkData := append([]byte("Carlina test profile\x00\x00"), compressed.Bytes()...)
	chunkType := []byte("iCCP")
	chunk := make([]byte, 0, 12+len(chunkData))
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(chunkData)))
	chunk = append(chunk, length...)
	chunk = append(chunk, chunkType...)
	chunk = append(chunk, chunkData...)
	checksumInput := append(append([]byte(nil), chunkType...), chunkData...)
	checksum := make([]byte, 4)
	binary.BigEndian.PutUint32(checksum, crc32.ChecksumIEEE(checksumInput))
	chunk = append(chunk, checksum...)

	result := make([]byte, 0, len(source)+len(chunk))
	result = append(result, source[:33]...)
	result = append(result, chunk...)
	result = append(result, source[33:]...)
	return result
}
