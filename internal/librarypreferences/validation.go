package librarypreferences

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var hexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

const maximumHistory = 50

func normalizeUUID(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if !uuidPattern.MatchString(v) {
		return "", ErrInvalidInput
	}
	return v, nil
}
func normalizeActor(a Actor, request bool) (Actor, error) {
	var e error
	if a.UserID, e = normalizeUUID(a.UserID); e != nil {
		return Actor{}, e
	}
	if a.SessionID, e = normalizeUUID(a.SessionID); e != nil {
		return Actor{}, e
	}
	a.CSRFHash = strings.ToLower(strings.TrimSpace(a.CSRFHash))
	a.RequestID = strings.TrimSpace(a.RequestID)
	if !hexPattern.MatchString(a.CSRFHash) || (request && !requestIDPattern.MatchString(a.RequestID)) {
		return Actor{}, ErrInvalidInput
	}
	return a, nil
}
func normalizeInput(in *PreferenceInput) error {
	var e error
	if in.AssetID, e = normalizeUUID(in.AssetID); e != nil {
		return e
	}
	if in.ExpectedRevisionID, e = normalizeUUID(in.ExpectedRevisionID); e != nil {
		return e
	}
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if !utf8.ValidString(in.IdempotencyKey) || in.IdempotencyKey == "" || len(in.IdempotencyKey) > 512 || strings.IndexFunc(in.IdempotencyKey, unicode.IsControl) >= 0 || in.ExpectedGeneration < 0 {
		return ErrInvalidInput
	}
	if in.Rating != nil && (*in.Rating < 1 || *in.Rating > 5) {
		return ErrInvalidInput
	}
	switch in.Operation {
	case Set:
		if (!in.Favorite && in.Rating == nil) || in.RestorePreferenceRevisionID != "" {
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
		if in.RestorePreferenceRevisionID, e = normalizeUUID(in.RestorePreferenceRevisionID); e != nil {
			return e
		}
	default:
		return ErrInvalidInput
	}
	return nil
}
func preferenceDigest(in PreferenceInput) string {
	r := ""
	if in.Rating != nil {
		r = fmt.Sprintf("%d", *in.Rating)
	}
	s := sha256.Sum256([]byte(fmt.Sprintf("library-asset=%s\\x00revision=%s\\x00generation=%d\\x00operation=%s\\x00favorite=%t\\x00rating=%s\\x00restore=%s", in.AssetID, in.ExpectedRevisionID, in.ExpectedGeneration, in.Operation, in.Favorite, r, in.RestorePreferenceRevisionID)))
	return hex.EncodeToString(s[:])
}
