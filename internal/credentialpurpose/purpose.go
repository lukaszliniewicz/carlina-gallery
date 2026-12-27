package credentialpurpose

import (
	"fmt"
	"regexp"
)

var (
	uuidPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	keyIDPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
)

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

// GenerationAttestation returns the purpose for the sealed attestation of one
// credential-key generation.
func GenerationAttestation(installationID string, generation int64, activeKeyID string) (string, error) {
	if err := validateCredentialKeyIdentity(installationID, generation, activeKeyID); err != nil {
		return "", err
	}
	return fmt.Sprintf("credential-key:attestation:%s:generation:%d:active:%s", installationID, generation, activeKeyID), nil
}

// RestoreProof returns the purpose for the external active-only restore proof
// of one credential-key generation.
func RestoreProof(installationID string, generation int64, activeKeyID string) (string, error) {
	if err := validateCredentialKeyIdentity(installationID, generation, activeKeyID); err != nil {
		return "", err
	}
	return fmt.Sprintf("credential-key:restore-proof:%s:generation:%d:active:%s", installationID, generation, activeKeyID), nil
}

// BackupManifest returns the purpose for one authenticated protected backup
// manifest. The backup UUID prevents a valid manifest from being replayed as a
// different bundle while the installation/key-generation identity binds it to
// the authority that created it.
func BackupManifest(installationID, backupID string, generation int64, activeKeyID string) (string, error) {
	if err := validateCredentialKeyIdentity(installationID, generation, activeKeyID); err != nil {
		return "", err
	}
	if err := validateUUID("backup ID", backupID); err != nil {
		return "", err
	}
	return fmt.Sprintf("setup-backup:manifest:%s:backup:%s:generation:%d:active:%s", installationID, backupID, generation, activeKeyID), nil
}

func validateCredentialKeyIdentity(installationID string, generation int64, activeKeyID string) error {
	if err := validateUUID("installation ID", installationID); err != nil {
		return err
	}
	if err := validatePositive("credential key generation", generation); err != nil {
		return err
	}
	if !keyIDPattern.MatchString(activeKeyID) {
		return fmt.Errorf("active credential key ID must match %s", keyIDPattern.String())
	}
	return nil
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
