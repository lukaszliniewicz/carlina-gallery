//go:build integration

package announce_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type announceFixture struct {
	pool      *pgxpool.Pool
	session   identity.Session
	libraryID string
	sourceID  string
	accountID string
	cipher    *identity.CredentialCipher
}

func newAnnounceFixture(t *testing.T) announceFixture {
	t.Helper()
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("announce"))
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	f := announceFixture{
		pool: pool, libraryID: fixture.LibraryID,
		session: identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}},
		cipher:  cipher,
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.connector_accounts (user_id, provider, server_url, external_subject, login_name, display_name, state)
			VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.test', 'person', 'person', 'Person', 'active')
			RETURNING connector_account_id::text`, fixture.Actor.UserID).Scan(&f.accountID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&f.sourceID); err != nil {
			return err
		}
		var policyID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&policyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.source_bindings (
				source_binding_id, library_id, kind, root_reference, local_root_path, local_folder_identity,
				state, active_policy_id, selection_generation, created_by, provenance, may_change
			) VALUES ($1::uuid, $2::uuid, 'local_readonly', 'photos', '/', '', 'active', $3::uuid, 1, $4::uuid, 'test', TRUE)`,
			f.sourceID, f.libraryID, policyID, fixture.Actor.UserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.source_selection_policies
				(policy_id, source_binding_id, version, name, default_action, case_mode, definition_digest, created_by)
			VALUES ($1::uuid, $2::uuid, 1, 'All folders', 'include', 'sensitive',
				'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff', $3::uuid)`,
			policyID, f.sourceID, fixture.Actor.UserID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO carlina.source_selection_activations
				(source_binding_id, previous_policy_id, new_policy_id, generation, activated_by, request_id)
			VALUES ($1::uuid, NULL, $2::uuid, 1, $3::uuid, 'test')`,
			f.sourceID, policyID, fixture.Actor.UserID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f announceFixture) addNextcloudListener(t *testing.T, path string) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.change_listeners (source_binding_id, connector_account_id, nextcloud_path)
		VALUES ($1::uuid, $2::uuid, $3) RETURNING listener_id::text`, f.sourceID, f.accountID, path).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f announceFixture) addChange(t *testing.T, listenerID, from, to string) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `
		INSERT INTO carlina.unheard_changes
			(listener_id, source_binding_id, root_reference, from_path, to_path, is_folder, changed_at)
		VALUES ($1::uuid, $2::uuid, 'photos', NULLIF($3, ''), NULLIF($4, ''), FALSE, clock_timestamp() - interval '1 minute')`,
		listenerID, f.sourceID, from, to); err != nil {
		t.Fatal(err)
	}
}

type blockingNextcloud struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (cloud *blockingNextcloud) LookAtChanges(ctx context.Context, _ announce.NextcloudFolder, _ []announce.Change) error {
	if cloud.calls.Add(1) == 1 {
		close(cloud.started)
		select {
		case <-cloud.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// atLock calls these around the question whether another process tells somebody already.
type atLock struct{ before, after func() }

type atLockKey struct{}

func (lock atLock) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(query.SQL, "pg_try_advisory_lock") {
		return ctx
	}
	if lock.before != nil {
		lock.before()
	}
	return context.WithValue(ctx, atLockKey{}, true)
}

func (lock atLock) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if lock.after != nil && ctx.Value(atLockKey{}) != nil {
		lock.after()
	}
}

// anotherPool connects to the same database again.
func (f announceFixture) anotherPool(t *testing.T, tracer pgx.QueryTracer, connections int32) *pgxpool.Pool {
	t.Helper()
	config := f.pool.Config()
	config.ConnConfig.Tracer, config.MaxConns, config.MinConns = tracer, connections, 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestTellerDoesNotSpinWhileAnotherWorkerTells(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	cloud := &blockingNextcloud{started: make(chan struct{}), release: make(chan struct{})}
	first := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
	refused := make(chan time.Time, 1)
	pool := f.anotherPool(t, atLock{after: func() {
		select {
		case refused <- time.Now():
		default:
		}
	}}, 4)
	second := announce.NewTeller(pool, f.cipher, cloud, func(string) string { return "Photos" })
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.Run(t.Context(), time.Millisecond, true, &strings.Builder{}) }()
	select {
	case <-cloud.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first teller did not start")
	}
	const poll = 500 * time.Millisecond
	secondDone := make(chan error, 1)
	go func() { secondDone <- second.Run(t.Context(), poll, true, &strings.Builder{}) }()
	var asked time.Time
	select {
	case asked = <-refused:
	case <-time.After(5 * time.Second):
		t.Fatal("the second teller did not ask whether it is alone")
	}
	close(cloud.release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(asked); elapsed < poll {
		t.Fatalf("the second teller returned after %s, while the listener was locked", elapsed)
	}
	if cloud.calls.Load() != 1 {
		t.Fatalf("LookAtChanges called %d times, want 1", cloud.calls.Load())
	}
}

// Both workers find out that somebody is due, and only then one of them tries in vain.
func TestAnotherWorkerWaitsAfterAFailureToo(t *testing.T) {
	f := newAnnounceFixture(t)
	f.addChange(t, f.addNextcloudListener(t, "/Cloud"), "/a.jpg", "/b.jpg")
	cloud := &scriptedNextcloud{problem: &announce.Problem{Reason: announce.Unreachable}}
	folderName := func(string) string { return "Photos" }
	var once sync.Once
	pool := f.anotherPool(t, atLock{before: func() {
		once.Do(func() {
			if err := announce.NewTeller(f.pool, f.cipher, cloud, folderName).Run(t.Context(), time.Millisecond, true, io.Discard); err != nil {
				t.Error(err)
			}
		})
	}}, 4)
	if err := announce.NewTeller(pool, f.cipher, cloud, folderName).Run(t.Context(), time.Millisecond, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 1 || f.countUnheard(t) != 1 {
		t.Fatalf("Nextcloud was asked %d times and %d changes wait, want 1 of each", cloud.calls, f.countUnheard(t))
	}
}

// Somebody chooses another folder in Nextcloud while the gallery still asks about the first.
func TestAnotherFolderHearsWhatTheFirstOneHasHeard(t *testing.T) {
	for name, problem := range map[string]error{"it works": nil, "it does not work": &announce.Problem{Reason: announce.Unreachable}} {
		t.Run(name, func(t *testing.T) {
			f := newAnnounceFixture(t)
			listener := f.addNextcloudListener(t, "/Cloud")
			f.addChange(t, listener, "/a.jpg", "/b.jpg")
			cloud := &scriptedNextcloud{problem: problem, block: make(chan struct{}), started: make(chan struct{}), once: true}
			teller := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
			done := make(chan error, 1)
			go func() { done <- teller.Run(t.Context(), time.Millisecond, true, io.Discard) }()
			select {
			case <-cloud.started:
			case <-time.After(5 * time.Second):
				t.Fatal("the teller did not start")
			}
			f.exec(t, `UPDATE carlina.change_listeners SET nextcloud_path = '/Other' WHERE listener_id = $1::uuid`, listener)
			cloud.mutex.Lock()
			cloud.problem = nil
			cloud.mutex.Unlock()
			close(cloud.block)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(cloud.folders) != 2 || cloud.folders[1].Path != "/Other" || f.countUnheard(t) != 0 {
				t.Fatalf("Nextcloud was asked about %v, and %d changes wait", cloud.folders, f.countUnheard(t))
			}
			if problem, failures, _, worked := f.listenerState(t, listener); problem != "" || failures != 0 || worked == nil {
				t.Fatalf("the other folder has the problem %q after %d failures, and worked at %v", problem, failures, worked)
			}
		})
	}
}

// The answer of an address that is not the one any more says nothing about the new one.
func TestALateAnswerSaysNothingAboutAnotherAddress(t *testing.T) {
	f := newAnnounceFixture(t)
	hook := announce.NewHook(f.pool, f.cipher, func(string) string { return "Photos" })
	actor := settings.Actor{UserID: f.session.User.ID, SessionID: f.session.ID, RequestID: "test"}
	good := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer good.Close()
	late := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if state, err := hook.Save(t.Context(), actor, good.URL, "another secret of somebody"); err != nil || state.Problem != "" {
			t.Errorf("save the other address: %+v, %v", state, err)
		}
		http.Error(writer, "no", http.StatusInternalServerError)
	}))
	defer late.Close()
	if _, err := hook.Save(t.Context(), actor, late.URL, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if state, err := hook.State(t.Context()); err != nil || state.Address != good.URL || state.Problem != "" || state.WorkedAt == nil {
		t.Fatalf("the state is %+v, %v", state, err)
	}
}

// Several administrators can save at once, so a request must not wait for a second connection.
func TestSavingAnAddressNeedsOneConnection(t *testing.T) {
	f := newAnnounceFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	hook := announce.NewHook(f.anotherPool(t, nil, 1), f.cipher, func(string) string { return "Photos" })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	actor := settings.Actor{UserID: f.session.User.ID, SessionID: f.session.ID, RequestID: "test"}
	if state, err := hook.Save(ctx, actor, server.URL, "0123456789abcdef"); err != nil || state.WorkedAt == nil {
		t.Fatalf("Save() = %+v, %v", state, err)
	}
}

func TestRepairingTheHookTellsWhatWaits(t *testing.T) {
	f := newAnnounceFixture(t)
	var good atomic.Bool
	var requests atomic.Int32
	var lastBody atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(request.Body)
		lastBody.Store(string(body))
		if !good.Load() {
			http.Error(writer, "not now", http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	hook := announce.NewHook(f.pool, f.cipher, func(string) string { return "Photos" })
	actor := settings.Actor{UserID: f.session.User.ID, SessionID: f.session.ID, RequestID: "test"}
	state, err := hook.Save(t.Context(), actor, server.URL, "0123456789abcdef")
	if err != nil || state.Problem == "" {
		t.Fatalf("first Save() = %+v, %v, want a problem", state, err)
	}
	var listener string
	if err := f.pool.QueryRow(t.Context(), `SELECT listener_id::text FROM carlina.change_listeners WHERE source_binding_id IS NULL`).Scan(&listener); err != nil {
		t.Fatal(err)
	}
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	good.Store(true)
	state, err = hook.Save(t.Context(), actor, server.URL, "")
	if err != nil || state.Problem != "" || state.WorkedAt == nil {
		t.Fatalf("second Save() = %+v, %v", state, err)
	}
	teller := announce.NewTeller(f.pool, f.cipher, nil, func(string) string { return "Photos" })
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 3 || !strings.Contains(lastBody.Load().(string), "/a.jpg") {
		t.Fatalf("requests = %d, last body = %s", requests.Load(), lastBody.Load())
	}
}

type scriptedNextcloud struct {
	mutex   sync.Mutex
	calls   int
	folders []announce.NextcloudFolder
	changes [][]announce.Change
	problem error
	block   chan struct{}
	started chan struct{}
	once    bool
}

func (cloud *scriptedNextcloud) LookAtChanges(ctx context.Context, folder announce.NextcloudFolder, changes []announce.Change) error {
	cloud.mutex.Lock()
	cloud.calls++
	call := cloud.calls
	cloud.folders = append(cloud.folders, folder)
	cloud.changes = append(cloud.changes, slices.Clone(changes))
	problem, block, started, once := cloud.problem, cloud.block, cloud.started, cloud.once
	cloud.mutex.Unlock()
	if call == 1 && block != nil {
		if started != nil {
			close(started)
		}
		if once {
			select {
			case <-block:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return problem
}

func (f announceFixture) listenerState(t *testing.T, listenerID string) (problem string, failures int, nextTry time.Time, worked *time.Time) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), `
		SELECT COALESCE(problem, ''), failures, next_try_at, worked_at
		FROM carlina.change_listeners WHERE listener_id = $1::uuid`, listenerID).Scan(&problem, &failures, &nextTry, &worked); err != nil {
		t.Fatal(err)
	}
	return problem, failures, nextTry, worked
}

func (f announceFixture) countUnheard(t *testing.T) (count int) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.unheard_changes`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestTellerRecordsOldNamesThatStayAndClearsItNextTime(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	f.addChange(t, listener, "/old.jpg", "")
	cloud := &scriptedNextcloud{problem: &announce.Problem{Reason: announce.OldNamesStay}}
	teller := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	problem, failures, nextTry, worked := f.listenerState(t, listener)
	if problem != announce.OldNamesStay || failures != 0 || worked == nil || nextTry.After(time.Now().Add(time.Second)) || f.countUnheard(t) != 0 {
		t.Fatalf("after old names stay: problem=%q failures=%d worked=%v next=%v unheard=%d", problem, failures, worked, nextTry, f.countUnheard(t))
	}
	cloud.problem = nil
	f.addChange(t, listener, "/new.jpg", "")
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	problem, _, _, worked = f.listenerState(t, listener)
	if problem != "" || worked == nil || f.countUnheard(t) != 0 {
		t.Fatalf("after a normal look: problem=%q worked=%v unheard=%d", problem, worked, f.countUnheard(t))
	}
}

func TestTellerWaitsLongerAfterEachFailureAndGivesUpAfterADay(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	cloud := &scriptedNextcloud{problem: &announce.Problem{Reason: announce.Unreachable}}
	teller := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
	before := time.Now()
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	problem, failures, nextTry, _ := f.listenerState(t, listener)
	if problem != announce.Unreachable || failures != 1 || nextTry.Before(before.Add(8*time.Second)) || nextTry.After(before.Add(15*time.Second)) {
		t.Fatalf("first failure: problem=%q failures=%d next=%v", problem, failures, nextTry)
	}
	f.exec(t, `UPDATE carlina.change_listeners SET next_try_at = clock_timestamp() - interval '1 second' WHERE listener_id = $1::uuid`, listener)
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	_, failures, nextTry, _ = f.listenerState(t, listener)
	if failures != 2 || nextTry.Before(time.Now().Add(15*time.Second)) {
		t.Fatalf("second failure: failures=%d next=%v", failures, nextTry)
	}
	f.exec(t, `UPDATE carlina.change_listeners SET failures = 10, next_try_at = clock_timestamp() - interval '1 second' WHERE listener_id = $1::uuid`, listener)
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	_, _, nextTry, _ = f.listenerState(t, listener)
	if nextTry.After(time.Now().Add(time.Hour+5*time.Second)) || nextTry.Before(time.Now().Add(time.Hour-5*time.Second)) {
		t.Fatalf("capped pause: next=%v", nextTry)
	}
	f.exec(t, `UPDATE carlina.unheard_changes SET changed_at = clock_timestamp() - interval '25 hours'`)
	calls := cloud.calls
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if f.countUnheard(t) != 0 || cloud.calls != calls {
		t.Fatalf("after a day: unheard=%d calls=%d, want 0 and no new call", f.countUnheard(t), cloud.calls-calls)
	}
}

func (f announceFixture) exec(t *testing.T, statement string, arguments ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), statement, arguments...); err != nil {
		t.Fatal(err)
	}
}

func TestTellerTellsNothingWhileThePersonOrTheAccountIsSwitchedOff(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	cloud := &scriptedNextcloud{}
	teller := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
	f.exec(t, `UPDATE carlina.users SET state = 'disabled', disabled_at = clock_timestamp() WHERE user_id = $1::uuid`, f.session.User.ID)
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 0 || f.countUnheard(t) != 1 {
		t.Fatalf("while the person is disabled: calls=%d unheard=%d", cloud.calls, f.countUnheard(t))
	}
	f.exec(t, `UPDATE carlina.users SET state = 'active', disabled_at = NULL WHERE user_id = $1::uuid`, f.session.User.ID)
	f.exec(t, `UPDATE carlina.connector_accounts SET state = 'revoked', revoked_at = clock_timestamp() WHERE connector_account_id = $1::uuid`, f.accountID)
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 0 || f.countUnheard(t) != 1 {
		t.Fatalf("while the account is switched off: calls=%d unheard=%d", cloud.calls, f.countUnheard(t))
	}
	f.exec(t, `UPDATE carlina.connector_accounts SET state = 'active', revoked_at = NULL WHERE connector_account_id = $1::uuid`, f.accountID)
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 1 || f.countUnheard(t) != 0 {
		t.Fatalf("after switching on again: calls=%d unheard=%d", cloud.calls, f.countUnheard(t))
	}
}

func TestACrashLosesNoChangeAndItMayArriveTwice(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	block := make(chan struct{})
	started := make(chan struct{})
	first := &scriptedNextcloud{block: block, started: started, once: true}
	teller := announce.NewTeller(f.pool, f.cipher, first, func(string) string { return "Photos" })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- teller.Run(ctx, time.Millisecond, true, &strings.Builder{}) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the teller did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if f.countUnheard(t) != 1 {
		t.Fatalf("after the crash, %d changes wait, want 1", f.countUnheard(t))
	}
	second := &scriptedNextcloud{}
	teller = announce.NewTeller(f.pool, f.cipher, second, func(string) string { return "Photos" })
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if len(first.changes) != 1 || len(second.changes) != 1 || !reflect.DeepEqual(first.changes[0], second.changes[0]) || f.countUnheard(t) != 0 {
		t.Fatalf("first=%+v second=%+v unheard=%d", first.changes, second.changes, f.countUnheard(t))
	}
}

func TestHookTellsWithASignatureAndIgnoresItsAnswer(t *testing.T) {
	f := newAnnounceFixture(t)
	const secret = "0123456789abcdef"
	var mutex sync.Mutex
	var requests []hookRequest
	var answerBody atomic.Value
	answerBody.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		mutex.Lock()
		requests = append(requests, hookRequest{method: request.Method, contentType: request.Header.Get("Content-Type"),
			signature: request.Header.Get(announce.SignatureHeader), body: string(body)})
		mutex.Unlock()
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(answerBody.Load().(string)))
	}))
	defer server.Close()
	hook := announce.NewHook(f.pool, f.cipher, func(string) string { return "Photos" })
	actor := settings.Actor{UserID: f.session.User.ID, SessionID: f.session.ID, RequestID: "test"}
	if _, err := hook.Save(t.Context(), actor, server.URL, secret); err != nil {
		t.Fatal(err)
	}
	var listener string
	if err := f.pool.QueryRow(t.Context(), `SELECT listener_id::text FROM carlina.change_listeners WHERE source_binding_id IS NULL`).Scan(&listener); err != nil {
		t.Fatal(err)
	}
	f.addChange(t, listener, "/old.jpg", "/new.jpg")
	teller := announce.NewTeller(f.pool, f.cipher, nil, func(string) string { return "Photos" })
	var out strings.Builder
	if err := teller.Run(t.Context(), time.Millisecond, true, &out); err != nil {
		t.Fatal(err)
	}
	mutex.Lock()
	got := append([]hookRequest(nil), requests...)
	mutex.Unlock()
	if len(got) != 2 {
		t.Fatalf("requests = %d, want an empty trial and the change: %+v", len(got), got)
	}
	last := got[1]
	if last.method != http.MethodPost || !strings.HasPrefix(last.contentType, "application/json") {
		t.Fatalf("request = %+v", last)
	}
	moment, signature, ok := strings.Cut(last.signature, ",")
	if !ok || !strings.HasPrefix(moment, "t=") {
		t.Fatalf("signature header = %q", last.signature)
	}
	timestampText := strings.TrimPrefix(moment, "t=")
	timestamp, err := strconv.ParseInt(timestampText, 10, 64)
	if err != nil || time.Since(time.Unix(timestamp, 0)).Abs() > time.Minute {
		t.Fatalf("time in signature = %q", moment)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestampText + "." + last.body))
	if signature != "v1="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature = %q, body = %q", signature, last.body)
	}
	var payload struct {
		Changes []struct {
			Folder    string    `json:"folder"`
			From      string    `json:"from"`
			To        string    `json:"to"`
			IsFolder  bool      `json:"is_folder"`
			ChangedAt time.Time `json:"changed_at"`
		} `json:"changes"`
	}
	if err := json.Unmarshal([]byte(last.body), &payload); err != nil || len(payload.Changes) != 1 ||
		payload.Changes[0].Folder != "Photos" || payload.Changes[0].From != "/old.jpg" || payload.Changes[0].To != "/new.jpg" ||
		payload.Changes[0].ChangedAt.IsZero() {
		t.Fatalf("payload = %+v, %v", payload, err)
	}
	if strings.Contains(last.body, secret) {
		t.Fatal("the secret was sent")
	}
	answerBody.Store("private answer /home/person/Secret.jpg")
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	out.Reset()
	if err := teller.Run(t.Context(), time.Millisecond, true, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "private answer") || strings.Contains(out.String(), "Secret.jpg") {
		t.Fatalf("output = %q", out.String())
	}
}

type hookRequest struct {
	method, contentType, signature, body string
}

func TestHookSecretIsBoundToItsAddress(t *testing.T) {
	f := newAnnounceFixture(t)
	hook := announce.NewHook(f.pool, f.cipher, func(string) string { return "Photos" })
	actor := settings.Actor{UserID: f.session.User.ID, SessionID: f.session.ID, RequestID: "test"}
	const first, second = "http://127.0.0.1:1/one", "http://127.0.0.1:1/two"
	// No request succeeds here; the address is saved with its problem.
	if _, err := hook.Save(t.Context(), actor, first, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if _, err := hook.Save(t.Context(), actor, second, ""); !errors.Is(err, announce.ErrInvalidSecret) {
		t.Fatalf("new address without a secret: %v, want ErrInvalidSecret", err)
	}
	if _, err := hook.Save(t.Context(), actor, second, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	var nonce, ciphertext []byte
	if err := f.pool.QueryRow(t.Context(), `
		SELECT secret_nonce, secret_ciphertext FROM carlina.change_listeners WHERE source_binding_id IS NULL`).Scan(&nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	secret, err := f.cipher.Open(credentialpurpose.ChangeHook(second), nonce, ciphertext)
	if err != nil || string(secret) != "0123456789abcdef" {
		t.Fatalf("open with the new address: %q, %v", secret, err)
	}
	if _, err := f.cipher.Open(credentialpurpose.ChangeHook(first), nonce, ciphertext); err == nil {
		t.Fatal("the secret opened for the old address")
	}
	if state, err := hook.Save(t.Context(), actor, "", ""); err != nil || state.Address != "" {
		t.Fatalf("ending the hook: %+v, %v", state, err)
	}
	var count int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.change_listeners WHERE source_binding_id IS NULL`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("listeners after ending the hook: %d, %v", count, err)
	}
}

func TestTheLengthOfASecretIsInCharacters(t *testing.T) {
	f := newAnnounceFixture(t)
	hook := announce.NewHook(f.pool, f.cipher, func(string) string { return "Photos" })
	actor := settings.Actor{UserID: f.session.User.ID, SessionID: f.session.ID, RequestID: "test"}
	for length, valid := range map[int]bool{15: false, 16: true, 256: true, 257: false} {
		_, err := hook.Save(t.Context(), actor, "http://127.0.0.1:1/", strings.Repeat("ą", length))
		if valid && err != nil || !valid && !errors.Is(err, announce.ErrInvalidSecret) {
			t.Errorf("a secret of %d characters: %v", length, err)
		}
	}
}

func TestWriteNotesOnlyChangesOfAFolderThatMayChange(t *testing.T) {
	f := newAnnounceFixture(t)
	nextcloud := f.addNextcloudListener(t, "/Cloud")
	var hook string
	if err := f.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.change_listeners (secret_nonce, secret_ciphertext)
		VALUES (decode('00', 'hex'), decode('00', 'hex')) RETURNING listener_id::text`).Scan(&hook); err != nil {
		t.Fatal(err)
	}
	write := func() {
		t.Helper()
		tx, err := f.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := announce.Write(t.Context(), tx, f.sourceID, announce.Change{From: "/a.jpg", To: "/b.jpg"}); err != nil {
			_ = tx.Rollback(t.Context())
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if f.countUnheard(t) != 2 {
		t.Fatalf("after a change, %d wait, want 2", f.countUnheard(t))
	}
	f.exec(t, `DELETE FROM carlina.unheard_changes`)
	f.exec(t, `UPDATE carlina.source_bindings SET may_change = FALSE WHERE source_binding_id = $1::uuid`, f.sourceID)
	write()
	if f.countUnheard(t) != 0 {
		t.Fatalf("when the folder may not change, %d wait", f.countUnheard(t))
	}
	f.exec(t, `UPDATE carlina.source_bindings SET may_change = TRUE, state = 'revoked' WHERE source_binding_id = $1::uuid`, f.sourceID)
	write()
	if f.countUnheard(t) != 0 {
		t.Fatalf("when the folder is gone, %d wait", f.countUnheard(t))
	}
	_ = nextcloud
}

func TestTellerTellsAtMostAHundredChangesAtOnce(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	for index := range 105 {
		f.addChange(t, listener, "/"+strconv.Itoa(index)+".jpg", "")
	}
	cloud := &scriptedNextcloud{}
	teller := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
	if err := teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if len(cloud.changes) != 2 || len(cloud.changes[0]) != 100 || len(cloud.changes[1]) != 5 || f.countUnheard(t) != 0 {
		t.Fatalf("calls=%d first=%d unheard=%d", len(cloud.changes), len(cloud.changes[0]), f.countUnheard(t))
	}
}

// Whoever ends it locks who hears of changes first, and then what waits for them.
func TestTellingDoesNotBlockSomebodyWhoEndsIt(t *testing.T) {
	f := newAnnounceFixture(t)
	listener := f.addNextcloudListener(t, "/Cloud")
	f.addChange(t, listener, "/a.jpg", "/b.jpg")
	cloud := &scriptedNextcloud{block: make(chan struct{}), started: make(chan struct{}), once: true}
	teller := announce.NewTeller(f.pool, f.cipher, cloud, func(string) string { return "Photos" })
	done := make(chan error, 1)
	go func() { done <- teller.Run(t.Context(), time.Millisecond, true, &strings.Builder{}) }()
	<-cloud.started
	end, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer end.Rollback(t.Context()) //nolint:errcheck
	if _, err := end.Exec(t.Context(), `SELECT FROM carlina.change_listeners FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	close(cloud.block)
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := f.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := end.Exec(t.Context(), `DELETE FROM carlina.change_listeners`); err != nil {
		t.Fatalf("end it: %v", err)
	}
	if err := end.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || f.countUnheard(t) != 0 {
		t.Fatalf("the teller: %v, %d changes wait", err, f.countUnheard(t))
	}
}
