package storage

import "testing"

func TestDeepZoomTileObjectKey(t *testing.T) {
	key, err := DeepZoomTileObjectKey(
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
		2, 8, 17, 3,
	)
	if err != nil {
		t.Fatal(err)
	}
	const want = "libraries/00000000-0000-4000-8000-000000000001/deep-zoom/00000000-0000-4000-8000-000000000002/g2/s8/17-3.jpg"
	if key != want {
		t.Fatalf("DeepZoomTileObjectKey() = %q, want %q", key, want)
	}
}

func TestDeepZoomTileObjectKeyRejectsUnsafeParts(t *testing.T) {
	for _, test := range []struct {
		name                          string
		libraryID, pyramidID          string
		generation, scaleFactor, x, y int
	}{
		{"library traversal", "../library", "00000000-0000-4000-8000-000000000002", 1, 1, 0, 0},
		{"pyramid traversal", "00000000-0000-4000-8000-000000000001", "../pyramid", 1, 1, 0, 0},
		{"zero generation", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", 0, 1, 0, 0},
		{"non-power scale", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", 1, 3, 0, 0},
		{"negative coordinate", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", 1, 1, -1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DeepZoomTileObjectKey(test.libraryID, test.pyramidID, test.generation, test.scaleFactor, test.x, test.y); err == nil {
				t.Fatal("DeepZoomTileObjectKey() error = nil")
			}
		})
	}
}
