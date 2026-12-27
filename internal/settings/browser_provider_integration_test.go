//go:build integration

package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBrowserProviderAppendAtomicAgainstPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	cipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	ring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := NewRepository(pool, ring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, ring.ActiveKeyID())
	admin := insertSettingsTestUser(t, ctx, pool, fmt.Sprintf("embedding.append.%d", time.Now().UnixNano()), "admin")
	var auth int64
	if err = pool.QueryRow(ctx, `SELECT auth_revision FROM carlina.users WHERE user_id=$1::uuid`, admin).Scan(&auth); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	session := insertActivationSessionForTest(t, ctx, pool, admin, auth, now, now.Add(time.Hour), now.Add(2*time.Hour))
	base, err := repo.StageBrowserRuntimeInitial(ctx, admin, session, InitialBrowserRuntimeStageInput{Preset: InitialBrowserRuntimePresetSigLIP2CPU, Credential: []byte(strings.Repeat("c", 32)), BuildDocument: func(slot string) (CanonicalDocument, error) {
		return CanonicalizeDocumentJSON([]byte(fmt.Sprintf(`{"providers":[{"key":"cpu","credential_slot_id":%q,"endpoint":"http://localhost"}]}`, slot)))
	}}, "base")
	if err != nil {
		t.Fatal(err)
	}
	builder := func(base RuntimeRevision, slot string) (CanonicalDocument, error) {
		var value struct {
			Providers []map[string]any `json:"providers"`
		}
		if err := json.Unmarshal(base.Document, &value); err != nil {
			return CanonicalDocument{}, err
		}
		value.Providers = append(value.Providers, map[string]any{"key": "custom", "credential_slot_id": slot, "endpoint": "http://localhost:8181"})
		return CanonicalizeTypedDocument(value)
	}
	stage := func(generation int64, baseID, sessionID string, credential []byte, build func(RuntimeRevision, string) (CanonicalDocument, error)) (StagedBrowserRuntime, error) {
		return repo.StageBrowserRuntimeProvider(ctx, admin, sessionID, BrowserRuntimeProviderInput{ProviderKey: "custom", ExpectedActivationGeneration: generation, ExpectedBaseRevisionID: baseID, Credential: credential, BuildDocument: build}, "append")
	}
	revokedSession := insertActivationSessionForTest(t, ctx, pool, admin, auth, now, now.Add(time.Hour), now.Add(2*time.Hour))
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test_revoked' WHERE session_id=$1::uuid`, revokedSession); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		generation    int64
		base, session string
		credential    []byte
		build         func(RuntimeRevision, string) (CanonicalDocument, error)
		want          error
	}{
		{"invalid bearer", 0, base.Revision.ID, session, []byte("bearer\r\ninjected"), builder, ErrInvalidInput}, {"oversize", 0, base.Revision.ID, session, []byte(strings.Repeat("x", 4097)), builder, ErrInvalidInput},
		{"generation", 1, base.Revision.ID, session, []byte(`{}`), builder, ErrConflict}, {"base", 0, "00000000-0000-4000-8000-000000000000", session, []byte(`{}`), builder, ErrConflict}, {"session", 0, base.Revision.ID, "00000000-0000-4000-8000-000000000000", []byte(`{}`), builder, ErrForbidden},
		{"revoked session", 0, base.Revision.ID, revokedSession, []byte("x"), builder, ErrForbidden},
		{"builder", 0, base.Revision.ID, session, []byte(`{}`), func(RuntimeRevision, string) (CanonicalDocument, error) {
			return CanonicalDocument{}, errors.New("sensitive")
		}, ErrRuntimeUse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := stage(tc.generation, tc.base, tc.session, tc.credential, tc.build)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error: %v", err)
			}
			if bytes.Count(tc.credential, []byte{0}) != len(tc.credential) {
				t.Fatal("credential not wiped")
			}
			assertStageSlotAbsent(t, ctx, pool, browserRuntimeProviderSlotKey("custom"))
			assertStageRevisionCount(t, ctx, pool, 1)
		})
	}
	nonAdmin := insertSettingsTestUser(t, ctx, pool, fmt.Sprintf("embedding.member.%d", time.Now().UnixNano()), "user")
	var memberAuth int64
	if err = pool.QueryRow(ctx, `SELECT auth_revision FROM carlina.users WHERE user_id=$1::uuid`, nonAdmin).Scan(&memberAuth); err != nil {
		t.Fatal(err)
	}
	memberSession := insertActivationSessionForTest(t, ctx, pool, nonAdmin, memberAuth, now, now.Add(time.Hour), now.Add(2*time.Hour))
	denied := []byte(`{}`)
	_, err = repo.StageBrowserRuntimeProvider(ctx, nonAdmin, memberSession, BrowserRuntimeProviderInput{ProviderKey: "custom", ExpectedBaseRevisionID: base.Revision.ID, Credential: denied, BuildDocument: builder}, "denied")
	if !errors.Is(err, ErrForbidden) || bytes.Count(denied, []byte{0}) != len(denied) {
		t.Fatalf("non-admin: %v", err)
	}
	assertStageSlotAbsent(t, ctx, pool, browserRuntimeProviderSlotKey("custom"))
	assertStageRevisionCount(t, ctx, pool, 1)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	revisions := make(chan StagedBrowserRuntime, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			credential := []byte("opaque")
			result, err := stage(0, base.Revision.ID, session, credential, builder)
			if bytes.Count(credential, []byte{0}) != len(credential) {
				results <- errors.New("not wiped")
				return
			}
			revisions <- result
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	close(revisions)
	successes, conflicts := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes %d conflicts %d", successes, conflicts)
	}
	var winner StagedBrowserRuntime
	for rev := range revisions {
		if rev.Revision.ID != "" {
			winner = rev
		}
	}
	if winner.Revision.SupersedesID == nil || *winner.Revision.SupersedesID != base.Revision.ID {
		t.Fatal("wrong base")
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_revision_secret_materials b JOIN carlina.runtime_revision_secret_materials n USING(secret_slot_id,material_version) WHERE b.revision_id=$1::uuid AND n.revision_id=$2::uuid`, base.Revision.ID, winner.Revision.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("base reference: %d %v", count, err)
	}
	var generation int64
	var active *string
	if err = pool.QueryRow(ctx, `SELECT runtime_configuration_activation_generation,runtime_configuration_revision_id::text FROM carlina.installation WHERE singleton`).Scan(&generation, &active); err != nil || generation != 0 || active != nil {
		t.Fatalf("activation changed: %d %v %v", generation, active, err)
	}
	var purpose, kind string
	if err = pool.QueryRow(ctx, `SELECT purpose,kind FROM carlina.runtime_secret_slots WHERE slot_key=$1`, browserRuntimeProviderSlotKey("custom")).Scan(&purpose, &kind); err != nil || purpose != "embedding.api_key" || kind != "api_key" {
		t.Fatalf("slot metadata: %s %s %v", purpose, kind, err)
	}
	var ciphertext []byte
	if err = pool.QueryRow(ctx, `SELECT m.ciphertext FROM carlina.runtime_secret_materials m JOIN carlina.runtime_secret_slots s USING(secret_slot_id) WHERE s.slot_key=$1`, browserRuntimeProviderSlotKey("custom")).Scan(&ciphertext); err != nil || bytes.Contains(ciphertext, []byte("opaque")) {
		t.Fatalf("ciphertext: %v", err)
	}

	unset, err := repo.StageBrowserRuntimeProvider(ctx, admin, session, BrowserRuntimeProviderInput{
		ProviderKey: "no-bearer", ExpectedBaseRevisionID: winner.Revision.ID,
		BuildDocument: func(base RuntimeRevision, slot string) (CanonicalDocument, error) {
			var value struct {
				Providers []map[string]any `json:"providers"`
			}
			if err := json.Unmarshal(base.Document, &value); err != nil {
				return CanonicalDocument{}, err
			}
			value.Providers = append(value.Providers, map[string]any{"key": "no-bearer", "credential_slot_id": slot, "endpoint": "http://localhost:8182"})
			return CanonicalizeTypedDocument(value)
		},
	}, "unset")
	if err != nil {
		t.Fatal(err)
	}
	var unsetSlot string
	var slotState string
	var materialVersion *int64
	if err = pool.QueryRow(ctx, `SELECT secret_slot_id::text,state,active_material_version FROM carlina.runtime_secret_slots WHERE slot_key=$1`, browserRuntimeProviderSlotKey("no-bearer")).Scan(&unsetSlot, &slotState, &materialVersion); err != nil || slotState != "unset" || materialVersion != nil {
		t.Fatalf("unset metadata: %s %v %v", slotState, materialVersion, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_secret_materials WHERE secret_slot_id=$1::uuid`, unsetSlot).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unset material: %d %v", count, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_revision_secret_materials WHERE revision_id=$1::uuid AND secret_slot_id=$2::uuid`, unset.Revision.ID, unsetSlot).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unset reference: %d %v", count, err)
	}
	if unset.CredentialStates[unsetSlot].State != "unset" {
		t.Fatal("unset projection changed")
	}
}
