package previews

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const settingsTopic = "previews"

// Settings is what an administrator can choose. Changing it never hides a
// finished picture.
type Settings struct {
	// The format and quality count for pictures that are made from now on.
	media.PreviewEncoding
	// LargeInAdvance asks for the large preview of every photo, not only of
	// those that somebody opens.
	LargeInAdvance bool `json:"large_in_advance"`
	// Round goes up by one when all previews are to be made again. Pictures of
	// an earlier round stay until their replacement is ready.
	Round int `json:"round"`
	// RemakeOthers asks for the pictures again that have another format or quality.
	// They too stay until their replacement is ready.
	RemakeOthers bool `json:"remake_others"`
}

func defaults() Settings {
	return Settings{PreviewEncoding: media.PreviewEncoding{Format: media.PreviewJPEG, Quality: media.QualityBalanced}, Round: 1}
}

// made is how and in which round a picture was made.
type made struct {
	encoding media.PreviewEncoding
	round    int
}

// again says whether a picture is to be made again. The SQL of backlog has the same rule.
// Those in full size do not stay long enough for that.
func (chosen Settings) again(size media.PreviewSize, picture made) bool {
	return size != media.PreviewFull && (picture.round < chosen.Round || chosen.RemakeOthers && picture.encoding != chosen.For(size))
}

func (repository *Repository) Settings(ctx context.Context) (Settings, error) {
	chosen := defaults()
	err := repository.records.Read(ctx, settingsTopic, &chosen)
	return chosen, err
}

// Save changes the format and quality of new pictures, and whether every photo gets a
// large one. If others are being made again at the moment, that ends with another
// format or quality: it was decided for the old one.
func (repository *Repository) Save(ctx context.Context, actor settings.Actor, encoding media.PreviewEncoding, largeInAdvance bool) error {
	return repository.change(ctx, actor, func(_ context.Context, _ pgx.Tx, chosen *Settings) error {
		if chosen.PreviewEncoding != encoding {
			chosen.PreviewEncoding, chosen.RemakeOthers = encoding, false
		}
		chosen.LargeInAdvance = largeInAdvance
		return nil
	})
}

// Remake asks for the pictures again that have another format or quality than the
// chosen one. If there are none, it starts a new round with all pictures. TopUp finds
// them.
func (repository *Repository) Remake(ctx context.Context, actor settings.Actor) error {
	return repository.change(ctx, actor, func(ctx context.Context, transaction pgx.Tx, chosen *Settings) error {
		others, err := countOthers(ctx, transaction, *chosen)
		if err != nil {
			return err
		}
		if others > 0 {
			chosen.RemakeOthers = true
			return nil
		}
		// An undo can have led back to an earlier round, of which there are newer pictures.
		var last int
		if err := transaction.QueryRow(ctx, `SELECT COALESCE(max(made_with), 0) FROM carlina.previews`).Scan(&last); err != nil {
			return fmt.Errorf("look for the last round of previews: %w", err)
		}
		chosen.Round = max(chosen.Round, last) + 1
		return nil
	})
}

func (repository *Repository) change(
	ctx context.Context, actor settings.Actor, apply func(context.Context, pgx.Tx, *Settings) error,
) error {
	return repository.records.Change(ctx, actor, settingsTopic, func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error) {
		chosen := defaults()
		if err := json.Unmarshal(current, &chosen); err != nil {
			return nil, fmt.Errorf("decode the settings of previews: %w", err)
		}
		return &chosen, apply(ctx, transaction, &chosen)
	})
}
