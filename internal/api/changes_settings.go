package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// SettingRecords puts settings of the whole gallery back.
type SettingRecords interface {
	PutBack(ctx context.Context, actor settings.Actor, topic string, before, after json.RawMessage) error
}

// takeSettingBack puts a setting, a folder or a member back as they were before a program
// has changed them. It does what the pages do, so whoever may not do that any more is
// refused here as well.
func takeSettingBack(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session, change changelog.Entry) {
	var step changelog.SettingStep
	if err := json.Unmarshal(change.Undo[0].Change, &step); err != nil {
		writeListError(writer, request, dependencies, fmt.Errorf("read how to take a setting back: %w", err))
		return
	}
	if !requireScope(writer, request, session, scopeOfSetting(step.Of)) {
		return
	}
	ctx, cancel := context.WithTimeout(changelog.TakingBack(context.WithoutCancel(request.Context()), change.ID, step), maximumChangeTime)
	defer cancel()
	var later bool
	var err error
	if step.Of == changelog.Rules {
		later, err = putRulesBack(ctx, dependencies.Sources, session, requestID(request), step)
	} else {
		err = putBack(ctx, dependencies, session, requestID(request), step)
	}
	if err == nil && !later {
		err = dependencies.ChangeLog.Done(ctx, change)
	}
	const operation = "take back a setting"
	switch {
	case err == nil:
		writeJSON(writer, http.StatusOK, photochanges.Result{Refused: []photochanges.Refusal{}, Pending: later})
	case errors.Is(err, changelog.ErrChangedSince), errors.Is(err, source.ErrNotFound), errors.Is(err, source.ErrConflict):
		writeListError(writer, request, dependencies, changelog.ErrChangedSince)
	case step.Of == changelog.Folder, step.Of == changelog.Rules:
		writeSourceError(writer, request, dependencies, operation, err)
	case step.Of == changelog.Library, step.Of == changelog.TimeZone, step.Of == changelog.Member:
		writeIdentityServiceError(writer, request, dependencies, operation, err)
	case step.Of == changelog.Search:
		writeLibrarySearchError(writer, request, dependencies, err)
	case step.Of == changelog.Nextcloud:
		writeNextcloudSettingsError(writer, request, dependencies, err)
	case step.Of == changelog.SearchModel:
		writeAISettingsError(writer, request, dependencies, err)
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
	default:
		writeListError(writer, request, dependencies, err)
	}
}

func scopeOfSetting(of string) identity.Scope {
	if of == changelog.Folder || of == changelog.Rules {
		return identity.ScopeImport
	}
	return identity.ScopeAdmin
}

func putBack(ctx context.Context, dependencies Dependencies, session identity.Session, requestID string, step changelog.SettingStep) error {
	actor := settings.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID}
	switch step.Of {
	case changelog.Nextcloud:
		now, err := dependencies.NextcloudSettings.Server(ctx)
		return change(step, now, err, func(before nextcloudsettings.Server) error {
			_, err := dependencies.NextcloudSettings.SaveServer(ctx, actor, before)
			return err
		})
	case changelog.Faces:
		now, err := dependencies.FaceSettings.Chosen(ctx)
		return change(step, now, err, func(before faces.Chosen) error {
			return dependencies.FaceSettings.Choose(ctx, actor, faces.Choice{Enabled: &before.Enabled, Model: &before.Model})
		})
	case changelog.SearchModel:
		models, err := dependencies.AISettings.SearchModels(ctx)
		return change(step, cmp.Or(models.NextSpaceID, models.SpaceID), err, func(before string) error {
			_, err := dependencies.AISettings.ChooseSearchModel(ctx, actor, before)
			return err
		})
	case changelog.Library:
		memberships, err := dependencies.Identity.ListMemberships(ctx, session.User.ID)
		var name string
		for _, membership := range memberships {
			if membership.LibraryID == step.ID {
				name = membership.LibraryName
			}
		}
		return change(step, name, err, func(before string) error {
			return dependencies.Admin.RenameLibrary(ctx, session, step.ID, before, requestID)
		})
	case changelog.TimeZone:
		zone, err := dependencies.TimeZones.TimeZone(ctx, session, step.ID)
		return change(step, zone.Name, err, func(before string) error {
			return saveTimeZone(ctx, dependencies, session, step.ID, before, requestID)
		})
	case changelog.Search:
		library, err := dependencies.LibrarySearch.Library(ctx, session.User.ID, step.ID)
		return change(step, library.Enabled, err, func(before bool) error {
			return dependencies.LibrarySearch.SetLibrary(ctx, search.Actor(actor), step.ID, before)
		})
	case changelog.Member:
		libraryID, userID, _ := strings.Cut(step.ID, "/")
		libraries, err := dependencies.Admin.ListLibraryDirectory(ctx, session.User.ID)
		return change(step, accessOf(libraries, libraryID, userID), err, func(before identity.Access) error {
			if before == (identity.Access{}) {
				return dependencies.Admin.RevokeMembership(ctx, session, libraryID, userID, requestID)
			}
			_, err := dependencies.Admin.SetMembership(ctx, session, libraryID, userID,
				identity.SetMembershipInput{Role: before.Role, LocationPrecision: before.LocationPrecision}, requestID)
			return err
		})
	case changelog.Folder:
		return putFolderBack(ctx, dependencies.Sources, session, requestID, step)
	}
	return dependencies.Settings.PutBack(ctx, actor, step.Of, step.Before, step.After)
}

// change puts a setting back if it is now still as the program has left it. LogSetting
// looks again, in the transaction that saves it.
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

// memberOf is empty for somebody who is not a member.
func memberOf(libraries []identity.LibraryDirectory, libraryID, userID string) identity.LibraryMember {
	for _, library := range libraries {
		for _, member := range library.Members {
			if library.LibraryID == libraryID && member.UserID == userID {
				return member
			}
		}
	}
	return identity.LibraryMember{}
}

func accessOf(libraries []identity.LibraryDirectory, libraryID, userID string) identity.Access {
	member := memberOf(libraries, libraryID, userID)
	return identity.Access{Role: member.Role, LocationPrecision: member.LocationPrecision}
}

// putRulesBack also says whether the rules only take effect later, because there are many
// photos. The entry of the log is then done with them, and stays if somebody stops it.
func putRulesBack(ctx context.Context, sources source.Service, session identity.Session, requestID string, step changelog.SettingStep) (later bool, err error) {
	selection, err := sources.GetSelection(ctx, session, step.ID)
	err = change(step, selection.ActivePolicy.ID, err, func(before string) error {
		result, err := sources.ActivateSelectionPolicy(ctx, session, step.ID, before, requestID, &selection.SelectionGeneration)
		later = result.Activation != nil && !result.Activated && result.Activation.State != "completed"
		return err
	})
	return later, err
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
