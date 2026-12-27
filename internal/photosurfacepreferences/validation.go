package photosurfacepreferences

import (
	"regexp"
	"strings"
)

var (
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	hexPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func normalizeActor(actor Actor) (Actor, error) {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(actor.SessionID) || !hexPattern.MatchString(actor.CSRFHash) {
		return Actor{}, ErrInvalidInput
	}
	return actor, nil
}

func normalizeInput(input Input) (Input, error) {
	if input.ExpectedGeneration < 0 ||
		(input.Layout != LayoutMosaic && input.Layout != LayoutGrid) ||
		(input.ThumbnailSize != ThumbnailCompact && input.ThumbnailSize != ThumbnailComfortable && input.ThumbnailSize != ThumbnailSpacious) {
		return Input{}, ErrInvalidInput
	}
	return input, nil
}
