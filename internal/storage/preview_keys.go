package storage

import "fmt"

// PreviewObjectKey names the file of one preview. A picture that is made again
// gets a new ID, so a file never changes and a late deletion hits only its own.
func PreviewObjectKey(previewID string) (string, error) {
	if !uuidPattern.MatchString(previewID) {
		return "", fmt.Errorf("preview ID must be a canonical UUID")
	}
	return "previews/" + previewID[:2] + "/" + previewID + ".jpg", nil
}
