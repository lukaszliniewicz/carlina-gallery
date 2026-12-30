//go:build integration && linux

package source_test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func changeOverBase(t *testing.T) *changing {
	t.Helper()
	g := newChanging(t)
	g.source = g.nextcloud
	readyForChangeOver(t, g.gallery)
	g.gallery.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g.gallery, "a.jpg", "a", 0, 0)
	g.work(t)
	return g
}

// changeOverWith runs another database operation while change-over holds its
// locks, then lets both end. A deadlock shows as an error from one of them.
func changeOverWith(t *testing.T, g *changing, operation func() error) (changeErr, operationErr error) {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseOnce)
	g.before("mutation_state IN ('trash_pending', 'restore_pending')", func() {
		close(held)
		<-release
	})
	var changing sync.WaitGroup
	changing.Add(1)
	go func() {
		defer changing.Done()
		look, _, err := changeOverCall(t, g.gallery)
		if err != nil {
			changeErr = err
			_ = look
		}
	}()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("change-over did not reach its locked checks")
	}
	working := make(chan error, 1)
	go func() { working <- operation() }()
	waitForLock(t, g, working)
	releaseOnce()
	changing.Wait()
	operationErr = <-working
	g.before("", nil)
	return changeErr, operationErr
}

// waitForLock waits until something else in the database waits for a lock. done says that it
// has ended without that.
func waitForLock(t *testing.T, g *changing, done <-chan error) {
	t.Helper()
	for limit := time.Now().Add(10 * time.Second); number(t, g.gallery, `
		SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("it did not wait for a lock: %v", err)
		default:
		}
		if time.Now().After(limit) {
			t.Fatal("it does not reach the lock")
		}
	}
}

// Whatever ends the sessions of a person locks their account first and other things
// later, so whoever waits for the account must not hold the source yet.
func TestTheAccountIsLockedBeforeTheSource(t *testing.T) {
	for name, change := range map[string]func(*changing) error{
		"change-over": func(g *changing) error {
			_, _, err := changeOverCall(t, g.gallery)
			return err
		},
		"reading from the disk": func(g *changing) error {
			_, _, err := setDiskCopy(t, g.gallery, g.session, "photos", "/", false)
			return err
		},
		"no longer reading from the disk": func(g *changing) error {
			_, err := clearDiskCopy(t, g.gallery, g.session)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := changeOverBase(t)
			ending, err := g.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer ending.Rollback(t.Context()) //nolint:errcheck
			if _, err := ending.Exec(t.Context(), `SELECT FROM carlina.users WHERE user_id = $1::uuid FOR UPDATE`, g.session.User.ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- change(g) }()
			waitForLock(t, g, done)
			if _, err := ending.Exec(t.Context(), `SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE NOWAIT`, g.nextcloud); err != nil {
				t.Errorf("it holds the source while it waits for the account: %v", err)
			}
			if err := ending.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChangeOverAndScanDoNotDeadlock(t *testing.T) {
	g := changeOverBase(t)
	g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE state = 'active'`)
	changeErr, scanErr := changeOverWith(t, g, func() error {
		return g.sources.RunScans(t.Context(), time.Millisecond, true, io.Discard)
	})
	if changeErr != nil || scanErr != nil {
		t.Fatalf("change-over = %v, scan = %v", changeErr, scanErr)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_bindings WHERE source_binding_id = $1::uuid AND kind = 'local_readonly' AND state = 'active'`, g.nextcloud); count != 1 {
		t.Fatal("the source is not local after the scan raced the change-over")
	}
}

func TestChangeOverAndGrantRevocationDoNotDeadlock(t *testing.T) {
	g := changeOverBase(t)
	changeErr, revokeErr := changeOverWith(t, g, func() error {
		return g.sources.RevokeBinding(t.Context(), g.session, g.nextcloud, "revoke")
	})
	if changeErr != nil {
		t.Fatalf("change-over = %v", changeErr)
	}
	if revokeErr != nil && !errors.Is(revokeErr, source.ErrNotFound) && !errors.Is(revokeErr, source.ErrConflict) {
		t.Fatalf("grant revocation = %v", revokeErr)
	}
	// Revocation either happened first, or it followed the change-over and revoked
	// the folder on this server.
	state := ""
	if revokeErr == nil {
		state = " AND state = 'revoked'"
	} else {
		state = " AND state = 'active'"
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_bindings WHERE source_binding_id = $1::uuid AND kind = 'local_readonly'`+state, g.nextcloud); count != 1 {
		t.Fatal("the source after revocation raced the change-over is not local")
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_grants WHERE source_grant_id = $1::uuid AND state = 'revoked' AND changed_over_at IS NOT NULL`, g.nextcloud); count != 1 {
		t.Fatal("the old grant is not marked as changed over")
	}
}

func TestChangeOverAndAccountDisconnectDoNotDeadlock(t *testing.T) {
	g := changeOverBase(t)
	changeErr, disconnectErr := changeOverWith(t, g, func() error {
		return g.people.RevokeNextcloudConnector(t.Context(), g.session, g.account, "disconnect")
	})
	if changeErr != nil || disconnectErr != nil {
		t.Fatalf("change-over = %v, disconnect = %v", changeErr, disconnectErr)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_bindings WHERE source_binding_id = $1::uuid AND kind = 'local_readonly' AND state = 'active'`, g.nextcloud); count != 1 {
		t.Fatal("disconnecting the account changed the folder")
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.assets WHERE state = 'active'`); count != 1 {
		t.Fatalf("photos after disconnecting = %d", count)
	}
}

func TestChangeOverAndMayChangeDoNotDeadlock(t *testing.T) {
	g := changeOverBase(t)
	var binding source.Binding
	changeErr, mayErr := changeOverWith(t, g, func() error {
		var err error
		binding, err = g.sources.SetMayChange(t.Context(), g.session, g.nextcloud, true, "may")
		return err
	})
	if changeErr != nil || mayErr != nil {
		t.Fatalf("change-over = %v, allow changes = %v", changeErr, mayErr)
	}
	if !binding.MayChange || binding.Kind != "local_readonly" {
		t.Fatalf("binding after allowing changes = %+v", binding)
	}
}

func TestChangeOverAndMoveDoNotDeadlock(t *testing.T) {
	g := changeOverBase(t)
	photo := assetByFile(t, g.gallery)["a.jpg"]
	if photo == "" {
		t.Fatal("the photo is not there before the move")
	}
	change, err := photochanges.Parse([]byte(`{"trash":true}`))
	if err != nil {
		t.Fatal(err)
	}
	service := photochanges.New(g.pool, photolist.New(g.pool), g.moves, nil, slog.New(slog.DiscardHandler))
	actor := photochanges.Actor{UserID: g.session.User.ID, SessionID: g.session.ID, CSRFHash: g.session.CSRFHash, RequestID: "test"}
	changeErr, moveErr := changeOverWith(t, g, func() error {
		result, err := service.Apply(t.Context(), actor, photolist.Which{Photos: []string{photo}}, change, func(photochanges.Progress) {})
		if err != nil {
			return err
		}
		if result.Changed != 0 || result.RefusedTotal != 1 {
			return fmt.Errorf("move result = %+v", result)
		}
		return nil
	})
	if changeErr != nil || moveErr != nil {
		t.Fatalf("change-over = %v, move = %v", changeErr, moveErr)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"a.jpg": "a"})
}
