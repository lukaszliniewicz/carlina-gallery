package credentialpurpose

import (
	"fmt"
	"regexp"
)

// KeyCheck is the purpose of the value that shows whether the key file belongs
// to this gallery.
const KeyCheck = "installation:key-check"

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// RuntimeMaterial returns the purpose for one immutable runtime secret
// material version.
func RuntimeMaterial(slotID string, materialVersion int64) (string, error) {
	if err := validateUUID("runtime secret slot ID", slotID); err != nil {
		return "", err
	}
	if err := validatePositive("runtime secret material version", materialVersion); err != nil {
		return "", err
	}
	return fmt.Sprintf("runtime-secret:%s:material:%d", slotID, materialVersion), nil
}

// NextcloudFlow returns the purpose for one pending Nextcloud Login Flow poll
// token.
func NextcloudFlow(flowID string) (string, error) {
	if err := validateUUID("Nextcloud flow ID", flowID); err != nil {
		return "", err
	}
	return "nextcloud:flow:" + flowID + ":poll_token", nil
}

// NextcloudOriginValidationFlow returns the purpose for the encrypted poll
// envelope of one temporary staged-origin validation attempt.  It deliberately
// differs from ordinary account-link/login flows so an authenticated envelope
// cannot be replayed across the two protocols.
func NextcloudOriginValidationFlow(attemptID string) (string, error) {
	if err := validateUUID("Nextcloud origin validation attempt ID", attemptID); err != nil {
		return "", err
	}
	return "nextcloud:origin-validation:" + attemptID + ":flow", nil
}

// NextcloudConnector returns the purpose for one Nextcloud connector app
// password.
func NextcloudConnector(connectorID string) (string, error) {
	if err := validateUUID("Nextcloud connector ID", connectorID); err != nil {
		return "", err
	}
	return "nextcloud:connector:" + connectorID + ":app_password", nil
}

// NextcloudCleanup returns the purpose for one pending Nextcloud app-password
// cleanup credential.
func NextcloudCleanup(cleanupID string) (string, error) {
	if err := validateUUID("Nextcloud cleanup ID", cleanupID); err != nil {
		return "", err
	}
	return "nextcloud:cleanup:" + cleanupID + ":app_password", nil
}

func validateUUID(name, value string) error {
	if !uuidPattern.MatchString(value) {
		return fmt.Errorf("%s must be a lowercase UUID", name)
	}
	return nil
}

func validatePositive(name string, value int64) error {
	if value <= 0 {
		return fmt.Errorf("%s must be positive", name)
	}
	return nil
}
