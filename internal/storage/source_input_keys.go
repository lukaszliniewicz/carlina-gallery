package storage

import "fmt"

// SourceInputObjectKey identifies one temporary input reservation, not an
// immutable original or catalog blob. A new acquisition has a new UUID, so
// delayed cleanup can never remove a later acquisition at the same key.
func SourceInputObjectKey(inputID string) (string, error) {
	if !uuidPattern.MatchString(inputID) {
		return "", fmt.Errorf("source input ID must be a canonical UUID")
	}
	return sourceInputNamespace + "/" + inputID + "/original", nil
}

// SourceWitnessKey names durable content identity, not a physical object. The
// reservation-specific SourceInputObjectKey is the only temporary byte locator.
func SourceWitnessKey(libraryID, sha256 string) (string, error) {
	if !uuidPattern.MatchString(libraryID) || len(sha256) != 64 {
		return "", fmt.Errorf("source witness requires a canonical library UUID and SHA-256")
	}
	for _, character := range sha256 {
		if character < '0' || character > '9' {
			if character < 'a' || character > 'f' {
				return "", fmt.Errorf("source witness SHA-256 must be canonical")
			}
		}
	}
	return "sources/" + libraryID + "/" + sha256, nil
}
