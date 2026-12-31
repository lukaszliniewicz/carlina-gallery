package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// A temporary input is the copy of an original that a photo is read from. It is never
// forced onto the disk: a power cut can empty it or take it away. Whoever reads it
// compares its checksum and has it fetched again.

const (
	sourceInputStagePrefix = "stage-input"
	sourceInputNamespace   = "inputs"
)

func temporaryInput(token string) bool { return strings.HasPrefix(token, sourceInputStagePrefix) }

func sourceInputStageToken(inputID string) (string, error) {
	if _, err := SourceInputObjectKey(inputID); err != nil {
		return "", err
	}
	return sourceInputStagePrefix + strings.ReplaceAll(inputID, "-", ""), nil
}

// StageSourceInput writes under the exact durable reservation identity. The
// caller must reserve capacity and hold a live producer lease before entering.
// Recovery can identify this stage even if the process dies before returning.
func (store *LocalStore) StageSourceInput(ctx context.Context, inputID string, source io.Reader, maximumBytes int64) (StagedObject, error) {
	token, err := sourceInputStageToken(inputID)
	if err != nil {
		return StagedObject{}, err
	}
	return store.stageObject(ctx, source, maximumBytes, token)
}

// CommitSourceInput confines an input stage to its reservation's object key.
// Catalog content identity is separate from this temporary physical locator.
func (store *LocalStore) CommitSourceInput(ctx context.Context, inputID string, staged StagedObject) (ObjectInfo, error) {
	token, err := sourceInputStageToken(inputID)
	if err != nil {
		return ObjectInfo{}, err
	}
	if staged.token != token {
		return ObjectInfo{}, ErrObjectConflict
	}
	key, _ := SourceInputObjectKey(inputID)
	return store.Commit(ctx, staged, key)
}

// SourceInputs returns the IDs of the inputs of which there is a file, finished or not.
func (store *LocalStore) SourceInputs() ([]string, error) {
	found := make(map[string]struct{})
	stages, err := os.ReadDir(store.staging)
	if err != nil {
		return nil, fmt.Errorf("list source input stages: %w", err)
	}
	for _, stage := range stages {
		if number, input := strings.CutPrefix(stage.Name(), sourceInputStagePrefix); input && len(number) == 32 {
			found[strings.Join([]string{number[:8], number[8:12], number[12:16], number[16:20], number[20:]}, "-")] = struct{}{}
		}
	}
	inputs, err := os.ReadDir(filepath.Join(store.root, sourceInputNamespace))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list source inputs: %w", err)
	}
	for _, input := range inputs {
		found[input.Name()] = struct{}{}
	}
	ids := make([]string, 0, len(found))
	for id := range found {
		if _, err := SourceInputObjectKey(id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// DeleteSourceInput removes one exact reservation through the bounded batch
// protocol. Capacity must remain charged until the complete operation succeeds.
func (store *LocalStore) DeleteSourceInput(ctx context.Context, inputID string) error {
	return store.DeleteSourceInputs(ctx, []string{inputID})
}

// DeleteSourceInputs removes at most sixteen unique reservation namespaces.
// The caller must own every durable reclamation claim, or know that nobody has a
// reservation. A file that a power cut brings back goes when the worker starts again.
// Partial deletion is retryable: missing bytes are safe, but unknown contents
// and links are not.
func (store *LocalStore) DeleteSourceInputs(ctx context.Context, inputIDs []string) error {
	if err := store.requireWritable(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(inputIDs) < 1 || len(inputIDs) > 16 {
		return fmt.Errorf("source input cleanup batch must contain between 1 and 16 reservations")
	}
	removals := make([]struct{ key, stagePath, directory string }, 0, len(inputIDs))
	seen := make(map[string]struct{}, len(inputIDs))
	for _, inputID := range inputIDs {
		key, err := SourceInputObjectKey(inputID)
		if err != nil {
			return err
		}
		if _, duplicate := seen[inputID]; duplicate {
			return fmt.Errorf("source input cleanup batch contains a duplicate reservation")
		}
		seen[inputID] = struct{}{}
		token, _ := sourceInputStageToken(inputID)
		_, objectPath, err := store.objectPath(key)
		if err != nil {
			return err
		}
		removals = append(removals, struct{ key, stagePath, directory string }{
			key: key, stagePath: filepath.Join(store.staging, token), directory: filepath.Dir(objectPath),
		})
	}
	if err := rejectNonDirectory(store.staging); err != nil {
		return err
	}
	if err := rejectNonDirectory(filepath.Join(store.root, sourceInputNamespace)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, removal := range removals {
		if err := ctx.Err(); err != nil {
			return err
		}
		if info, err := os.Lstat(removal.stagePath); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("source input stage is not a regular file")
			}
			if err := os.Remove(removal.stagePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove source input stage: %w", err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect source input stage: %w", err)
		}
		if _, err := store.removeObject(ctx, removal.key); err != nil && !errors.Is(err, ErrObjectNotFound) {
			return err
		}
		if err := os.Remove(removal.directory); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove source input directory: %w", err)
		}
	}
	return ctx.Err()
}
