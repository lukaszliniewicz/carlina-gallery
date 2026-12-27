package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var _ PairCommitter = (*LocalStore)(nil)

// CommitPair durably publishes both objects and consumes both staged names.
// On error it returns no success facts and may leave immutable destination links;
// the caller must Abort both stages, including names already removed before a
// staging-directory sync failed. Identical duplicate keys are valid, but the
// same staged handle cannot be passed twice.
func (store *LocalStore) CommitPair(ctx context.Context, stages [2]StagedObject, keys [2]string) ([2]ObjectInfo, error) {
	return store.commitPair(ctx, stages, keys, syncDirectory)
}

func (store *LocalStore) commitPair(ctx context.Context, stages [2]StagedObject, keys [2]string, syncDir func(string) error) ([2]ObjectInfo, error) {
	var zero [2]ObjectInfo
	if err := store.requireWritable(); err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if syncDir == nil {
		syncDir = syncDirectory
	}
	release, err := store.acquireMutationGuard(ctx, false)
	if err != nil {
		return zero, err
	}
	defer release()
	var stagePaths, objectPaths, normalized [2]string
	for i := range stages {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		var err error
		stagePaths[i], err = store.stagePath(stages[i])
		if err != nil {
			return zero, err
		}
		normalized[i], objectPaths[i], err = store.objectPath(keys[i])
		if err != nil {
			return zero, err
		}
		if err := store.ensureObjectParent(objectPaths[i]); err != nil {
			return zero, err
		}
		info, err := os.Lstat(stagePaths[i])
		if errors.Is(err, os.ErrNotExist) {
			return zero, fmt.Errorf("staged object is unavailable")
		}
		if err != nil {
			return zero, fmt.Errorf("inspect staged object: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() != stages[i].Bytes || !digestPattern.MatchString(stages[i].SHA256) {
			return zero, fmt.Errorf("staged object facts are invalid")
		}
	}
	if stages[0].token == stages[1].token {
		return zero, fmt.Errorf("duplicate staged handle")
	}
	var created [2]bool
	for i := range stages {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		err := os.Link(stagePaths[i], objectPaths[i])
		created[i] = err == nil
		if err != nil && !errors.Is(err, os.ErrExist) {
			return zero, fmt.Errorf("publish immutable object %q: %w", normalized[i], err)
		}
		if !created[i] {
			existing, err := hashRegularFile(ctx, objectPaths[i])
			if err != nil {
				return zero, fmt.Errorf("verify existing object %q: %w", normalized[i], err)
			}
			if existing.Bytes != stages[i].Bytes || existing.SHA256 != stages[i].SHA256 {
				return zero, ErrObjectConflict
			}
		}
	}
	for i := range stages {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if created[i] {
			if err := syncDir(filepath.Dir(objectPaths[i])); err != nil {
				return zero, fmt.Errorf("sync committed object directory: %w", err)
			}
		}
	}
	for i := range stages {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if err := os.Remove(stagePaths[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
			return zero, fmt.Errorf("remove committed stage: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := syncDir(store.staging); err != nil {
		return zero, fmt.Errorf("sync staging directory: %w", err)
	}
	var result [2]ObjectInfo
	for i := range stages {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		info, err := store.statPath(normalized[i], objectPaths[i])
		if err != nil {
			return zero, err
		}
		info.SHA256 = stages[i].SHA256
		info.Created = created[i]
		result[i] = info
	}
	return result, nil
}
