package faces

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// The models that tell faces apart, as the settings and the page call them. These names stay
// when package media prepares the faces in another way.
const (
	// SFace comes with the gallery.
	SFace = "sface"
	// BuffaloL finds more, and has terms that somebody has to accept.
	BuffaloL = "buffalo_l"
)

var inMedia = map[string]string{SFace: media.SFace, BuffaloL: media.BuffaloL}

// BuffaloLFile is the file of BuffaloL in the folder for models.
const BuffaloLFile = "w600k_r50.onnx"

// buffaloL is where InsightFace publishes the model. It may not be passed on, so every
// gallery gets it from there, after somebody has accepted its terms.
var buffaloL = modelfiles.File{
	Name: BuffaloLFile, Bytes: 174_383_860, SHA256: "4c06341c33c2ca1f86781dab0e829f88ad5b64be9fba56e56bc9ebdefc619e43",
	In: &modelfiles.Member{Name: "buffalo_l.zip", At: 128_360_048, Bytes: 160_260_914},
}

const buffaloLAddress = "https://github.com/deepinsight/insightface/releases/download/v0.7/"

func (chosen record) model() string { return cmp.Or(chosen.Model, SFace) }

// busy returns Models, or the model that is in use if nobody has ever chosen one.
func (chosen record) busy() []string {
	if len(chosen.Models) == 0 {
		return []string{SFace}
	}
	return chosen.Models
}

// needsFiles says whether BuffaloL has to be there.
func (chosen record) needsFiles() bool {
	return chosen.Enabled && chosen.model() == BuffaloL || slices.Contains(chosen.Models, BuffaloL)
}

// Service is the settings of faces with the files of BuffaloL, which are a field for tests.
type Service struct {
	*Repository
	Files    *modelfiles.Files
	fetching *modelfiles.Fetching
}

// NewService looks at nothing yet.
func NewService(repository *Repository, directory string) *Service {
	files := modelfiles.New(directory, buffaloLAddress, buffaloL)
	return &Service{Repository: repository, Files: files, fetching: modelfiles.NewFetching(files)}
}

// The states of the model that somebody has chosen.
const (
	// StateFetching means that its files are on their way.
	StateFetching = "fetching"
	// StateLearning means that it looks at the faces, while the one from before is in use.
	StateLearning = "learning"
	StateInUse    = "in_use"
)

// Model is the model that somebody has chosen, and how far it is.
type Model struct {
	Name  string `json:"name"`
	State string `json:"state"`
	// Bytes is what the gallery fetches for BuffaloL. Problem says why it does not come.
	Bytes        int64              `json:"bytes"`
	FetchedBytes int64              `json:"fetched_bytes"`
	Problem      modelfiles.Problem `json:"problem"`
}

// Model says how far the model is that somebody has chosen.
func (service *Service) Model(ctx context.Context) (Model, error) {
	chosen, err := service.settings(ctx)
	if err != nil {
		return Model{}, err
	}
	model := Model{Name: chosen.model(), State: StateFetching}
	model.Bytes, model.FetchedBytes = service.Files.Sizes()
	switch busy := chosen.busy(); {
	case busy[0] == model.Name:
		model.State = StateInUse
	case slices.Contains(busy, model.Name) || model.Name == SFace:
		model.State = StateLearning
	default:
		model.Problem = service.fetching.Problem()
	}
	return model, nil
}

// Choose is that of Repository, and sees to what follows from another model.
func (service *Service) Choose(ctx context.Context, actor settings.Actor, choice Choice) error {
	if err := service.Repository.Choose(ctx, actor, choice); err != nil {
		return err
	}
	if chosen, err := service.settings(ctx); err == nil && !chosen.needsFiles() {
		service.fetching.Stop()
	}
	service.fetching.Again()
	return nil
}

// Run gets the files of the model that somebody has chosen, and has it look at the faces,
// until the context ends.
func (service *Service) Run(ctx context.Context, logger *slog.Logger) {
	service.fetching.Run(ctx, logger, service.follow)
}

// follow does what is left to do after somebody has chosen a model.
func (service *Service) follow(ctx context.Context) error {
	var chosen record
	ready, missing := service.fetching.Fetch(ctx, func(ctx context.Context) (needed bool, err error) {
		chosen, err = service.settings(ctx)
		return chosen.needsFiles(), err
	})
	// The way back to SFace needs no files, although BuffaloL is still in use.
	if missing != nil && chosen.model() == BuffaloL {
		return missing
	}
	remove := chosen.Leftover && !chosen.needsFiles()
	if remove {
		if err := service.Files.Remove(); err != nil {
			return fmt.Errorf("remove the files of a model for faces: %w", err)
		}
	}
	err := service.records.Follow(ctx, settingsTopic, func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error) {
		var now record
		if err := json.Unmarshal(current, &now); err != nil {
			return nil, fmt.Errorf("decode the settings of faces: %w", err)
		}
		before := now
		// Somebody may have stopped the download only just now. The next look removes it.
		if remove && !now.needsFiles() {
			now.Leftover = false
		}
		if ready || now.model() != BuffaloL {
			if err := now.learn(ctx, transaction); err != nil {
				return nil, err
			}
		}
		if now.Leftover == before.Leftover && slices.Equal(now.busy(), before.busy()) {
			return nil, nil
		}
		return now, nil
	})
	if err != nil {
		return fmt.Errorf("change the model for faces: %w", err)
	}
	_, err = service.TopUp(ctx)
	return errors.Join(missing, err)
}

// learn has the chosen model look at all faces. The one from before stays in use until
// changeOver, so that it still finds the people whom somebody has named. As long as nobody
// has, the chosen one is in use at once, and a new gallery does the work only once.
func (chosen *record) learn(ctx context.Context, transaction pgx.Tx) error {
	used, model := chosen.busy()[0], chosen.model()
	if used == model {
		chosen.Models = []string{model}
		return chosen.forgetVectors(ctx, transaction)
	}
	known, err := people.Known(ctx, transaction)
	if err != nil {
		return err
	}
	if known {
		chosen.Models = []string{used, model}
		return chosen.forgetVectors(ctx, transaction)
	}
	return chosen.use(ctx, transaction, model)
}

// use has all faces compared by a model from now on.
func (chosen *record) use(ctx context.Context, transaction pgx.Tx, model string) error {
	chosen.Models = []string{model}
	if err := chosen.forgetVectors(ctx, transaction); err != nil {
		return err
	}
	return people.UseModel(ctx, transaction, inMedia[model])
}

// forgetVectors deletes the vectors of all other models.
func (chosen record) forgetVectors(ctx context.Context, transaction pgx.Tx) error {
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.face_vectors WHERE model <> ALL($1::text[])`, chosen.models()); err != nil {
		return fmt.Errorf("delete the vectors of other models: %w", err)
	}
	return nil
}

// changeOver puts the second model to use when it has looked at the faces that the first
// one knows. One in a hundred may be missing, because some photos can be damaged. If more
// are, something is wrong with the model.
func (repository *Repository) changeOver(ctx context.Context) error {
	return repository.records.Follow(ctx, settingsTopic, func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error) {
		var chosen record
		if err := json.Unmarshal(current, &chosen); err != nil {
			return nil, fmt.Errorf("decode the settings of faces: %w", err)
		}
		// If somebody has just changed their mind, follow sees to the second one.
		if !chosen.Enabled || len(chosen.Models) < 2 || chosen.Models[1] != chosen.model() {
			return nil, nil
		}
		var ready bool
		if err := transaction.QueryRow(ctx, `
			SELECT NOT EXISTS (
				SELECT FROM carlina.jobs
				WHERE kind = ANY($3::text[]) AND (state = 'running' OR state = 'queued' AND available_at <= statement_timestamp())
			) AND (
				SELECT 100 * count(*) FILTER (WHERE vector.face_id IS NULL) <= count(*)
				FROM carlina.face_vectors AS known
				JOIN carlina.faces AS face USING (face_id)
				JOIN carlina.assets AS asset ON asset.current_revision_id = face.revision_id AND asset.state = 'active'
				LEFT JOIN carlina.face_vectors AS vector ON vector.face_id = known.face_id AND vector.model = $2
				WHERE known.model = $1
			)`, inMedia[chosen.Models[0]], inMedia[chosen.Models[1]], []string{JobKind, media.FaceMarkJobKind}).Scan(&ready); err != nil {
			return nil, fmt.Errorf("look how many faces a model knows: %w", err)
		}
		if !ready {
			return nil, nil
		}
		err := chosen.use(ctx, transaction, chosen.Models[1])
		return chosen, err
	})
}
