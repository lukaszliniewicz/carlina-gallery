package source

import (
	"maps"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

// The format of a photo does not depend on where it is.
func TestDiscoveryFindsTheSameFormatsEverywhere(t *testing.T) {
	t.Parallel()
	formats := func(objects []discoveredObject) map[string]string {
		result := make(map[string]string, len(objects))
		for _, object := range objects {
			result[object.Name] = object.MediaType
		}
		return result
	}
	want := map[string]string{"Album": "", "Camera.NEF": "image/x-carlina-nef", "Scan.TIFF": "image/tiff"}

	objects, ignored := convertDAVEntries([]nextcloud.DAVEntry{
		{Path: "/Album", Name: "Album", FileID: "1", IsCollection: true},
		{Path: "/Camera.NEF", Name: "Camera.NEF", FileID: "2", MediaType: "image/x-dcraw"},
		{Path: "/Scan.TIFF", Name: "Scan.TIFF", FileID: "3", MediaType: "application/tiff"},
		{Path: "/installer.dmg", Name: "installer.dmg", FileID: "4", MediaType: "application/octet-stream"},
		{Path: "/photo.jpg", Name: "photo.jpg", FileID: "5", MediaType: "image/x-nikon-nef"},
	})
	if got := formats(objects); !maps.Equal(got, want) || ignored != 2 {
		t.Errorf("Nextcloud: %v, ignored %d", got, ignored)
	}
	objects, ignored = localObjects([]LocalEntry{
		{Path: "/Album", Name: "Album", IsCollection: true}, {Path: "/Camera.NEF", Name: "Camera.NEF"},
		{Path: "/Scan.TIFF", Name: "Scan.TIFF"}, {Path: "/installer.dmg", Name: "installer.dmg"},
	}, 1)
	if got := formats(objects); !maps.Equal(got, want) || ignored != 1 {
		t.Errorf("server: %v, ignored %d", got, ignored)
	}
}
