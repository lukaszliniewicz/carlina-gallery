package storage

import "testing"

func TestPreviewObjectKey(t *testing.T) {
	key, err := PreviewObjectKey("3f2504e0-4f89-41d3-9a0c-0305e82c3301", ".jxl")
	face, faceErr := FaceObjectKey("3f2504e0-4f89-41d3-9a0c-0305e82c3301")
	if faceErr != nil || face != "faces/3f/3f2504e0-4f89-41d3-9a0c-0305e82c3301.jpg" {
		t.Errorf("FaceObjectKey() = %q, %v", face, faceErr)
	}
	if err != nil || key != "previews/3f/3f2504e0-4f89-41d3-9a0c-0305e82c3301.jxl" {
		t.Fatalf("preview key = %q, %v", key, err)
	}
	if err := validateObjectKey(key); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "..", "3F2504E0-4F89-41D3-9A0C-0305E82C3301", "../../3f2504e0-4f89-41d3-9a0c-0305e82c3301"} {
		if key, err := PreviewObjectKey(id, ".jpg"); err == nil || key != "" {
			t.Errorf("preview ID %q gave key %q, %v", id, key, err)
		}
	}
}
