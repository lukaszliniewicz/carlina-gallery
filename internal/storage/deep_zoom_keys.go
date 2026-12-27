package storage

import (
	"fmt"
	"path"
	"strconv"
	"strings"
)

// DeepZoomTileObjectKey returns the closed, server-owned key for one fixed
// JPEG tile. Deep-zoom tiles deliberately use coordinates rather than content
// addressing: a durable pyramid row can therefore identify a missing or
// unreferenced tile without requiring an object-store listing operation.
func DeepZoomTileObjectKey(libraryID, pyramidID string, generation, scaleFactor, x, y int) (string, error) {
	libraryID = strings.ToLower(strings.TrimSpace(libraryID))
	pyramidID = strings.ToLower(strings.TrimSpace(pyramidID))
	if !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(pyramidID) {
		return "", fmt.Errorf("deep-zoom library and pyramid IDs must be UUIDs")
	}
	if generation < 1 || scaleFactor < 1 || scaleFactor&(scaleFactor-1) != 0 || x < 0 || y < 0 {
		return "", fmt.Errorf("deep-zoom tile coordinates are invalid")
	}
	key := path.Join(
		"libraries", libraryID, "deep-zoom", pyramidID,
		"g"+strconv.Itoa(generation), "s"+strconv.Itoa(scaleFactor),
		strconv.Itoa(x)+"-"+strconv.Itoa(y)+".jpg",
	)
	if err := validateObjectKey(key); err != nil {
		return "", err
	}
	return key, nil
}
