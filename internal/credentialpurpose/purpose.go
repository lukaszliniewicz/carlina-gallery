package credentialpurpose

import (
	"fmt"
	"regexp"
)

// KeyCheck is the purpose of the value that shows whether the key file belongs
// to this gallery.
const KeyCheck = "installation:key-check"

var (
	uuidPattern        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	providerKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
)

// AIProvider returns the purpose for the key of one AI provider. The address is
// part of it, so a kept key can only be opened for the address it was entered for.
func AIProvider(providerKey, endpoint string) (string, error) {
	if !providerKeyPattern.MatchString(providerKey) {
		return "", fmt.Errorf("AI provider key is not valid")
	}
	return "ai-provider:" + providerKey + ":" + endpoint, nil
}

// ChangeHook returns the purpose for the secret of the address that hears of changes to
// files. As with an AI provider, the address is part of it.
func ChangeHook(address string) string { return "change-hook:" + address }

// NextcloudFlow returns the purpose for one pending Nextcloud Login Flow poll
// token.
func NextcloudFlow(flowID string) (string, error) {
	if err := validateUUID("Nextcloud flow ID", flowID); err != nil {
		return "", err
	}
	return "nextcloud:flow:" + flowID + ":poll_token", nil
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
