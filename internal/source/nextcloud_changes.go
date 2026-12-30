package source

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

const nextcloudLookRemoteBudget = 2 * time.Minute

type davLookClient interface {
	ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error)
	StatDAVEntry(context.Context, string, string, []byte, string) (nextcloud.DAVEntry, error)
}

type lookClient struct {
	ctx      context.Context
	client   davLookClient
	user     string
	login    string
	password []byte
	listings map[string]lookListing
}

type lookListing struct {
	paths map[string]bool
	err   error
}

func (look *lookClient) list(folder string) (map[string]bool, error) {
	if known, seen := look.listings[folder]; seen {
		return known.paths, known.err
	}
	entries, err := look.client.ListDAVDirectory(look.ctx, look.user, look.login, look.password, folder)
	if err != nil {
		look.listings[folder] = lookListing{err: err}
		return nil, err
	}
	paths := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.Path != "" {
			paths[entry.Path] = true
		}
	}
	look.listings[folder] = lookListing{paths: paths}
	return paths, nil
}

func (look *lookClient) stat(remote string) (nextcloud.DAVEntry, error) {
	return look.client.StatDAVEntry(look.ctx, look.user, look.login, look.password, remote)
}

// listOrAbove lists the folder, or the nearest one above it that exists. The
// way up ends at the linked folder. Only when that is missing is it gone.
func (look *lookClient) listOrAbove(folder, linked string) error {
	if _, err := look.list(folder); err == nil {
		return nil
	} else if !errors.Is(err, nextcloud.ErrDAVNotFound) {
		return err
	}
	for folder != linked {
		folder = path.Dir(folder)
		if _, err := look.list(folder); err == nil {
			return nil
		} else if !errors.Is(err, nextcloud.ErrDAVNotFound) {
			return err
		}
	}
	return nextcloud.ErrDAVNotFound
}

type lookChange struct {
	from, to string
}

// LookAtChanges makes Nextcloud look at the places that the gallery has changed.
// It is called by the teller. An old name that stays in a listing is not tried
// again; the state of the listener says old_names_stay.
func (coordinator *Coordinator) LookAtChanges(ctx context.Context, link announce.NextcloudFolder, changes []announce.Change) error {
	if len(changes) == 0 {
		return nil
	}
	if !uuidPattern.MatchString(link.AccountID) {
		return &announce.Problem{Reason: announce.PasswordRefused}
	}
	credential, err := coordinator.credentials.LoadNextcloudCredentialForWorker(ctx, link.AccountID)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return &announce.Problem{Reason: announce.PasswordRefused, Cause: err}
		}
		return fmt.Errorf("load Nextcloud credential for changes: %w", err)
	}
	if credential.Account.ID != link.AccountID || credential.Account.Provider != "nextcloud" ||
		credential.Account.State != "active" || credential.Account.ExternalSubject == "" || credential.LoginName == "" {
		return &announce.Problem{Reason: announce.PasswordRefused}
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
			return &announce.Problem{Reason: announce.SwitchedOff, Cause: nextcloudsettings.ErrSwitchedOff}
		}
		return &announce.Problem{Reason: announce.Unreachable}
	}
	client, ok := binding.DAV().(davLookClient)
	if !ok {
		return &announce.Problem{Reason: announce.Unreachable, Cause: errors.New("Nextcloud connection cannot list changes")}
	}
	linked, err := nextcloud.NormalizeDAVPath(link.Path)
	if err != nil {
		return &announce.Problem{Reason: announce.FolderMissing}
	}
	remoteContext, cancel := context.WithTimeout(ctx, nextcloudLookRemoteBudget)
	defer cancel()
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &announce.Problem{Reason: announce.Unreachable}
	}
	defer coordinator.releaseRemote()

	mapped := make([]lookChange, 0, len(changes))
	there := map[string]bool{} // at the end, whether each name should be there
	parents := make([]string, 0, 2*len(changes))
	seenParents := map[string]bool{}
	addParent := func(folder string) {
		if !seenParents[folder] {
			seenParents[folder] = true
			parents = append(parents, folder)
		}
	}
	for _, change := range changes {
		var mappedChange lookChange
		if change.From != "" {
			if remote, err := accountPathForLocal(link.Path, link.LocalPath, change.From); err == nil {
				mappedChange.from = remote
				there[remote] = false
				addParent(path.Dir(remote))
			}
		}
		if change.To != "" {
			if remote, err := accountPathForLocal(link.Path, link.LocalPath, change.To); err == nil {
				mappedChange.to = remote
				there[remote] = true
				addParent(path.Dir(remote))
			}
		}
		if mappedChange.from != "" || mappedChange.to != "" {
			mapped = append(mapped, mappedChange)
		}
	}
	if len(mapped) == 0 {
		return nil
	}
	look := &lookClient{
		ctx: remoteContext, client: client, user: credential.Account.ExternalSubject,
		login: credential.LoginName, password: credential.AppPassword,
		listings: map[string]lookListing{},
	}
	for _, folder := range parents {
		if !pathContains(linked, folder) {
			folder = linked
		}
		if err := look.listOrAbove(folder, linked); err != nil {
			return lookProblem(ctx, err)
		}
	}
	oldNamesStay := false
	for _, change := range mapped {
		if change.from == "" || there[change.from] {
			continue
		}
		if listing, listed := look.listings[path.Dir(change.from)]; listed && listing.err == nil && listing.paths[change.from] {
			oldNamesStay = true
		}
	}
	seenTo := map[string]bool{}
	for _, change := range mapped {
		if change.to == "" || seenTo[change.to] {
			continue
		}
		seenTo[change.to] = true
		if listing, listed := look.listings[path.Dir(change.to)]; listed && listing.err == nil && listing.paths[change.to] {
			continue
		}
		if _, err := look.stat(change.to); err != nil && !errors.Is(err, nextcloud.ErrDAVNotFound) {
			return lookProblem(ctx, err)
		}
	}
	if oldNamesStay {
		return &announce.Problem{Reason: announce.OldNamesStay}
	}
	return nil
}

// lookProblem says in one word why Nextcloud could not be asked.
func lookProblem(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &announce.Problem{Reason: announce.Unreachable}
	case errors.Is(err, nextcloudsettings.ErrSwitchedOff):
		return &announce.Problem{Reason: announce.SwitchedOff, Cause: nextcloudsettings.ErrSwitchedOff}
	case errors.Is(err, nextcloud.ErrUnauthorized), errors.Is(err, identity.ErrForbidden), errors.Is(err, identity.ErrUnauthenticated):
		return &announce.Problem{Reason: announce.PasswordRefused, Cause: nextcloud.ErrUnauthorized}
	case errors.Is(err, nextcloud.ErrDAVForbidden):
		return &announce.Problem{Reason: announce.NotPermitted, Cause: nextcloud.ErrDAVForbidden}
	case errors.Is(err, nextcloud.ErrDAVNotFound):
		return &announce.Problem{Reason: announce.FolderMissing, Cause: nextcloud.ErrDAVNotFound}
	default:
		return &announce.Problem{Reason: announce.Unreachable}
	}
}
