package preferences

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	uuidPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	hexPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

const maximumHistory = 50

func normalizeUUID(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if !uuidPattern.MatchString(v) {
		return "", ErrInvalidInput
	}
	return v, nil
}
func normalizeActor(a Actor, request bool) (Actor, error) {
	var err error
	if a.UserID, err = normalizeUUID(a.UserID); err != nil {
		return Actor{}, err
	}
	if a.SessionID, err = normalizeUUID(a.SessionID); err != nil {
		return Actor{}, err
	}
	a.CSRFHash = strings.ToLower(strings.TrimSpace(a.CSRFHash))
	a.RequestID = strings.TrimSpace(a.RequestID)
	if !hexPattern.MatchString(a.CSRFHash) || request && !requestIDPattern.MatchString(a.RequestID) {
		return Actor{}, ErrInvalidInput
	}
	return a, nil
}
func normalizeIdempotency(v string) (string, error) {
	if !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return "", ErrInvalidInput
	}
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 512 {
		return "", ErrInvalidInput
	}
	return v, nil
}
func preferenceDigest(in PreferenceInput) string {
	rating := ""
	if in.Rating != nil {
		rating = fmt.Sprintf("%d", *in.Rating)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("asset=%s\x00revision=%s\x00generation=%d\x00operation=%s\x00favorite=%t\x00rating=%s\x00restore=%s", in.AssetID, in.ExpectedRevisionID, in.ExpectedGeneration, in.Operation, in.Favorite, rating, in.RestorePreferenceRevisionID)))
	return hex.EncodeToString(sum[:])
}
func normalizeInput(in *PreferenceInput) error {
	var err error
	if in.AssetID, err = normalizeUUID(in.AssetID); err != nil {
		return err
	}
	if in.ExpectedRevisionID, err = normalizeUUID(in.ExpectedRevisionID); err != nil {
		return err
	}
	if in.IdempotencyKey, err = normalizeIdempotency(in.IdempotencyKey); err != nil {
		return err
	}
	if in.ExpectedGeneration < 0 {
		return ErrInvalidInput
	}
	if in.Rating != nil && (*in.Rating < 1 || *in.Rating > 5) {
		return ErrInvalidInput
	}
	switch in.Operation {
	case Set:
		if !in.Favorite && in.Rating == nil || in.RestorePreferenceRevisionID != "" {
			return ErrInvalidInput
		}
	case Clear:
		if in.Favorite || in.Rating != nil || in.RestorePreferenceRevisionID != "" {
			return ErrInvalidInput
		}
	case Restore:
		if in.Favorite || in.Rating != nil {
			return ErrInvalidInput
		}
		if in.RestorePreferenceRevisionID, err = normalizeUUID(in.RestorePreferenceRevisionID); err != nil {
			return err
		}
	default:
		return ErrInvalidInput
	}
	return nil
}
