package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// takeSettingBack puts a folder or its rules back as they were before a program has changed
// them. It does what the pages do, so whoever may not do that any more is refused here as
// well.
func takeSettingBack(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session, change changelog.Entry) {
	if !requireScope(writer, request, session, identity.ScopeImport) {
		return
	}
	ctx, cancel := context.WithTimeout(changelog.Quietly(context.WithoutCancel(request.Context())), maximumChangeTime)
	defer cancel()
	var step changelog.SettingStep
	err := json.Unmarshal(change.Undo[0].Change, &step)
	if err == nil {
		err = putBack(ctx, dependencies, session, requestID(request), step)
	}
	if err == nil {
		err = dependencies.ChangeLog.Done(ctx, change)
	}
	switch {
	case err == nil:
		writeJSON(writer, http.StatusOK, photochanges.Result{Refused: []photochanges.Refusal{}})
	case errors.Is(err, changelog.ErrChangedSince), errors.Is(err, source.ErrNotFound), errors.Is(err, source.ErrConflict):
		writeListError(writer, request, dependencies, changelog.ErrChangedSince)
	default:
		writeSourceError(writer, request, dependencies, "take back a change of a folder", err)
	}
}

func putBack(ctx context.Context, dependencies Dependencies, session identity.Session, requestID string, step changelog.SettingStep) error {
	if step.Of == changelog.Rules {
		selection, err := dependencies.Sources.GetSelection(ctx, session, step.ID)
		return change(step, selection.ActivePolicy.ID, err, func(before string) error {
			_, err := dependencies.Sources.ActivateSelectionPolicy(ctx, session, step.ID, before, requestID)
			return err
		})
	}
	return putFolderBack(ctx, dependencies.Sources, session, requestID, step)
}

// change puts something back if it is now still as the program has left it.
func change[Setting comparable](step changelog.SettingStep, now Setting, err error, save func(before Setting) error) error {
	var before, after Setting
	if err := errors.Join(err, json.Unmarshal(step.Before, &before), json.Unmarshal(step.After, &after)); err != nil {
		return err
	}
	if now != after {
		return changelog.ErrChangedSince
	}
	return save(before)
}

// putFolderBack removes a folder that a program has added, or adds one that it has
// removed, with the rules of that time.
func putFolderBack(ctx context.Context, sources source.Service, session identity.Session, requestID string, step changelog.SettingStep) error {
	var before *source.LoggedFolder
	if err := json.Unmarshal(step.Before, &before); err != nil {
		return err
	}
	if before == nil {
		return sources.RevokeBinding(ctx, session, step.ID, requestID)
	}
	var created bool
	if before.Kind == "local_readonly" {
		result, err := sources.CreateLocalBinding(ctx, session, source.CreateLocalBindingInput{
			LibraryID: before.LibraryID, RootID: before.RootID, RootPath: before.RootPath, Selection: &before.Selection}, requestID)
		if err != nil {
			return err
		}
		created = result.Created
	} else {
		result, err := sources.CreateGrant(ctx, session, source.CreateGrantInput{
			LibraryID: before.LibraryID, ConnectorAccountID: before.ConnectorAccountID, RootPath: before.RootPath, Selection: &before.Selection}, requestID)
		if err != nil {
			return err
		}
		created = result.Created
	}
	if !created {
		return changelog.ErrChangedSince
	}
	return nil
}
