package source

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// maximumExamples is how many files a preview names in each direction.
const maximumExamples = 12

// SelectionExample is a file for which other rules would decide differently.
type SelectionExample struct {
	// Photo is the ID of its photo, if it has been imported.
	Photo string `json:"photo,omitempty"`
	Path  string `json:"path"`
	file  string
}

// SelectionEffect is what other rules would do with the files that are there.
type SelectionEffect struct {
	Evaluation SelectionEvaluation `json:"evaluation"`
	Leaving    []SelectionExample  `json:"leaving"`
	Coming     []SelectionExample  `json:"coming"`
}

// effectOf goes through all files of a source. decide gets the path below the chosen
// folder and whether the file is in the gallery now. It answers whether the file was
// chosen before, and whether it is with the other rules.
func effectOf(ctx context.Context, tx pgx.Tx, authorization selectionAuthorization, decide func(path string, inGallery bool) (was, is bool, err error)) (SelectionEffect, error) {
	effect := SelectionEffect{Leaving: []SelectionExample{}, Coming: []SelectionExample{}}
	rows, err := tx.Query(ctx, `
		SELECT file.source_object_id::text, file.path, COALESCE(decision.action = 'include', FALSE)
		FROM carlina.source_objects AS file
		LEFT JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = file.source_object_id AND decision.policy_id = $2::uuid
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active'
		ORDER BY file.path, file.source_object_id`, authorization.SourceBindingID, authorization.ActivePolicyID)
	if err != nil {
		return SelectionEffect{}, fmt.Errorf("go through the files of a source: %w", err)
	}
	var id, absolute string
	var inGallery bool
	_, err = pgx.ForEachRow(rows, []any{&id, &absolute, &inGallery}, func() error {
		path, err := selectionRelativePath(authorization, absolute)
		if err != nil {
			return err
		}
		was, is, err := decide(path, inGallery)
		if err != nil {
			return err
		}
		effect.Evaluation.add(was, is)
		examples := &effect.Coming
		if was {
			examples = &effect.Leaving
		}
		if was != is && len(*examples) < maximumExamples {
			*examples = append(*examples, SelectionExample{Path: path, file: id})
		}
		return nil
	})
	if err != nil {
		return SelectionEffect{}, fmt.Errorf("go through the files of a source: %w", err)
	}
	return effect, effect.findPhotos(ctx, tx)
}

func (evaluation *SelectionEvaluation) add(was, is bool) {
	evaluation.Evaluated++
	if is {
		evaluation.Included++
	} else {
		evaluation.Excluded++
	}
	switch {
	case was && !is:
		evaluation.Changed++
		evaluation.Hidden++
	case is && !was:
		evaluation.Changed++
		evaluation.Reactivated++
	}
}

func (effect *SelectionEffect) findPhotos(ctx context.Context, tx pgx.Tx) error {
	examples := map[string]*SelectionExample{}
	for _, list := range [][]SelectionExample{effect.Leaving, effect.Coming} {
		for index := range list {
			examples[list[index].file] = &list[index]
		}
	}
	files := make([]string, 0, len(examples))
	for file := range examples {
		files = append(files, file)
	}
	rows, err := tx.Query(ctx, `
		SELECT source_object_id::text, asset_id::text FROM carlina.source_assets WHERE source_object_id = ANY($1::uuid[])`, files)
	if err != nil {
		return fmt.Errorf("find the photos of examples: %w", err)
	}
	var file, photo string
	if _, err := pgx.ForEachRow(rows, []any{&file, &photo}, func() error {
		examples[file].Photo = photo
		return nil
	}); err != nil {
		return fmt.Errorf("find the photos of examples: %w", err)
	}
	return nil
}
