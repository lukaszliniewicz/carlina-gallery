package storage

import "fmt"

// PreviewObjectKey names the file of one preview. Its ending is .jpg or .jxl. A
// picture that is made again gets a new ID, so a file never changes and a late
// deletion hits only its own.
func PreviewObjectKey(previewID, ending string) (string, error) {
	return pictureKey("previews", previewID, ending)
}

// FaceObjectKey names the file with the cut-out of one face. It lies in the store
// of the previews.
func FaceObjectKey(faceID string) (string, error) {
	return pictureKey("faces", faceID, ".jpg")
}

func pictureKey(folder, id, ending string) (string, error) {
	if !uuidPattern.MatchString(id) {
		return "", fmt.Errorf("the ID of a file in %s must be a canonical UUID", folder)
	}
	return folder + "/" + id[:2] + "/" + id + ending, nil
}
