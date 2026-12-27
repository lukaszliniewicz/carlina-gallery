package previews

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const settingsTopic = "previews"

// Settings is what an administrator can choose. Changing it never hides a
// finished picture.
type Settings struct {
	// LargeInAdvance asks for the large preview of every photo, not only of
	// those that somebody opens.
	LargeInAdvance bool `json:"large_in_advance"`
	// Round goes up by one when all previews are to be made again. Pictures of
	// an earlier round stay until their replacement is ready.
	Round int `json:"round"`
}

func (repository *Repository) Settings(ctx context.Context) (Settings, error) {
	chosen := Settings{Round: 1}
	err := repository.records.Read(ctx, settingsTopic, &chosen)
	return chosen, err
}

// SaveLargeInAdvance keeps the round.
func (repository *Repository) SaveLargeInAdvance(ctx context.Context, actor settings.Actor, wanted bool) error {
	return repository.change(ctx, actor, func(chosen *Settings) { chosen.LargeInAdvance = wanted })
}

// MakeAllAgain starts a new round. TopUp then finds the pictures of older ones.
func (repository *Repository) MakeAllAgain(ctx context.Context, actor settings.Actor) error {
	return repository.change(ctx, actor, func(chosen *Settings) { chosen.Round++ })
}

func (repository *Repository) change(ctx context.Context, actor settings.Actor, apply func(*Settings)) error {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return err
	}
	apply(&chosen)
	return repository.records.Write(ctx, actor, settingsTopic, chosen)
}
