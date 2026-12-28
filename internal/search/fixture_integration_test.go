//go:build integration

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// searchFixture is a library with search and a connected model. Its first photo
// was uploaded by the owner of the library, the second one is in the Nextcloud
// of a manager.
type searchFixture struct {
	embeddingFixture
	pool       *pgxpool.Pool
	repository *Repository
	nextcloud  searchSourceAuthority
	space      Space
	sessions   map[string]string
}

func newSearchFixture(t *testing.T, external bool) *searchFixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := &searchFixture{pool: pool, sessions: map[string]string{}}
	if f.repository, err = NewRepository(pool, queue); err != nil {
		t.Fatal(err)
	}
	f.embeddingFixture = insertEmbeddingFixture(t, t.Context(), pool, "one")
	f.exec(t, `UPDATE carlina.blobs SET purpose = 'cache' WHERE blob_id = (SELECT blob_id FROM carlina.asset_revisions WHERE revision_id = $1::uuid)`, f.RevisionIDs[1])
	manager := f.member(t, "manager", "manager")
	f.nextcloud = insertSearchSourceAuthority(t, t.Context(), pool, f.embeddingFixture, "one", manager)
	f.space = f.connect(t, "first", external)
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, f.UserID), f.LibraryID, true); err != nil {
		t.Fatal(err)
	}
	return f
}

// actor is somebody who is signed in.
func (f *searchFixture) actor(t *testing.T, userID string) Actor {
	t.Helper()
	if f.sessions[userID] == "" {
		f.sessions[userID] = f.gallery.SignIn(t, userID).SessionID
	}
	return Actor{UserID: userID, SessionID: f.sessions[userID]}
}

func (f *searchFixture) exec(t *testing.T, statement string, arguments ...any) {
	t.Helper()
	testsupport.Exec(t, f.pool, statement, arguments...)
}

func (f *searchFixture) in(t *testing.T, change func(pgx.Tx) error) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), f.pool, change); err != nil {
		t.Fatal(err)
	}
}

func (f *searchFixture) member(t *testing.T, name, role string) string {
	t.Helper()
	var userID string
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO carlina.users (username, display_name) VALUES ($1, $1) RETURNING user_id::text`, name).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if role != "" {
		f.exec(t, `INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by) VALUES ($1::uuid, $2::uuid, $3, $4::uuid)`,
			f.LibraryID, userID, role, f.UserID)
	}
	return userID
}

func testProvider(key string, external bool) (ProviderDefinition, SpaceDefinition) {
	kind := ProviderOwn
	if external {
		kind = ProviderLlamaCPP
	}
	return ProviderDefinition{
			Key: key, Kind: kind, DisplayName: "The " + key, ConfigDigest: hexDigest(key + " address"),
			RequiresDisclosure: external, Capabilities: json.RawMessage(`{"image":true,"text":true}`),
		}, SpaceDefinition{
			ProviderKey: key, Key: "space", Version: 1, DisplayName: "Model of " + key, ModelID: "model", ModelRevision: "1",
			Dimension: 128, NativeDimension: 128, AdapterContract: "test-v1", PreprocessingDigest: strings.Repeat("b", 64),
			InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: hexDigest(key + " 1"),
		}
}

// connect does what the settings do after a test that has passed.
func (f *searchFixture) connect(t *testing.T, key string, external bool) Space {
	t.Helper()
	provider, definition := testProvider(key, external)
	f.save(t, provider, definition)
	spaces, err := f.repository.ListSpaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(spaces, func(space Space) bool { return space.ProviderKey == key })
	if index < 0 {
		t.Fatalf("%s is not connected: %+v", key, spaces)
	}
	return spaces[index]
}

func (f *searchFixture) save(t *testing.T, provider ProviderDefinition, definition SpaceDefinition) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error {
		return f.repository.SaveProviderTx(t.Context(), tx, provider, []SpaceDefinition{definition})
	})
}

func (f *searchFixture) retire(t *testing.T, key string) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error { return f.repository.RetireProviderTx(t.Context(), tx, key) })
}

func (f *searchFixture) choose(t *testing.T, space Space) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error { return f.repository.ChooseModelTx(t.Context(), tx, Actor{}, space.ID) })
}

// allow approves the uploaded photo and the Nextcloud, each by its owner.
func (f *searchFixture) allow(t *testing.T, space Space) {
	t.Helper()
	if err := f.repository.Allow(t.Context(), f.actor(t, f.UserID), f.LibraryID, space.ID, true, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.Allow(t.Context(), f.actor(t, f.nextcloud.SourceOwnerID), f.LibraryID, space.ID, true, []string{f.nextcloud.SourceGrantID}); err != nil {
		t.Fatal(err)
	}
}

// missing lists the photos that the model should get, and expects those with the
// given numbers.
func (f *searchFixture) missing(t *testing.T, space Space, want ...int) []Photo {
	t.Helper()
	photos, err := f.repository.Missing(t.Context(), space, 10)
	if err != nil {
		t.Fatal(err)
	}
	var found []int
	sorted := []Photo{}
	for number, assetID := range f.AssetIDs {
		if index := slices.IndexFunc(photos, func(photo Photo) bool { return photo.AssetID == assetID }); index >= 0 {
			found = append(found, number)
			sorted = append(sorted, photos[index])
		}
	}
	if !slices.Equal(found, want) {
		t.Fatalf("missing photos %v, want %v", found, want)
	}
	return sorted
}

// steps are all the moments at which a photo is checked.
func (f *searchFixture) steps(t *testing.T, space Space, photo Photo) map[string]error {
	t.Helper()
	_, opened := f.repository.Open(t.Context(), space, photo)
	return map[string]error{
		"open": opened, "send": f.repository.Authorize(t.Context(), space, photo), "store": f.repository.Store(t.Context(), space, photo, testVector(space)),
	}
}

func testVector(space Space) []float32 {
	vector := make([]float32, space.Dimension)
	vector[0] = 1
	return vector
}

// fill stores a vector for everything that the model may have.
func (f *searchFixture) fill(t *testing.T, space Space) {
	t.Helper()
	photos, err := f.repository.Missing(t.Context(), space, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, photo := range photos {
		if err := f.repository.Store(t.Context(), space, photo, testVector(space)); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *searchFixture) vectors(t *testing.T, space Space) int {
	t.Helper()
	var count int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.photo_vectors WHERE space_id = $1::uuid AND embedding IS NOT NULL`, space.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (f *searchFixture) models(t *testing.T) SearchModels {
	t.Helper()
	models, err := f.repository.Models(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return models
}

// changeSource goes forward and back again, so that afterwards everything is as
// it was, except for the numbers.
func (f *searchFixture) changeSource(t *testing.T, what string) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error { return f.changeSourceTx(t.Context(), tx, what) })
}

func (f *searchFixture) changeSourceTx(ctx context.Context, tx pgx.Tx, what string) error {
	sourceID, owner := f.nextcloud.SourceGrantID, f.nextcloud.SourceOwnerID
	if _, err := tx.Exec(ctx, `SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, sourceID); err != nil {
		return err
	}
	var err error
	switch what {
	case "source":
		_, err = tx.Exec(ctx, `UPDATE carlina.source_bindings SET authority_revision = authority_revision + 2 WHERE source_binding_id = $1::uuid`, sourceID)
	case "folders":
		if _, err = tx.Exec(ctx, `
			INSERT INTO carlina.source_selection_activations (source_binding_id, previous_policy_id, new_policy_id, generation, activated_by, request_id)
			SELECT source_binding_id, active_policy_id, active_policy_id, selection_generation + step, $2::uuid, 'test ' || step
			FROM carlina.source_bindings, generate_series(1, 2) AS step WHERE source_binding_id = $1::uuid`, sourceID, owner); err == nil {
			_, err = tx.Exec(ctx, `UPDATE carlina.source_bindings SET selection_generation = selection_generation + 2 WHERE source_binding_id = $1::uuid`, sourceID)
		}
	case "rules":
		for range 2 {
			if err = f.setRulesTx(ctx, tx, nil); err != nil {
				return err
			}
		}
	}
	return err
}

// setRulesTx gives the Nextcloud rules for search, or none.
func (f *searchFixture) setRulesTx(ctx context.Context, tx pgx.Tx, rules *source.SelectionDefinition) error {
	sourceID, owner := f.nextcloud.SourceGrantID, f.nextcloud.SourceOwnerID
	var policyID *string
	if rules != nil {
		compiled, err := source.CompileSelection(*rules)
		if err != nil {
			return err
		}
		definition, err := json.Marshal(compiled.Definition())
		if err != nil {
			return err
		}
		policyID = new(string)
		if err := tx.QueryRow(ctx, `
			WITH known AS (
				SELECT policy_id, definition_digest FROM carlina.source_processing_policies WHERE source_binding_id = $1::uuid
			), added AS (
				INSERT INTO carlina.source_processing_policies (source_binding_id, purpose, version, definition, definition_digest, created_by)
				SELECT $1::uuid, 'embedding', count(*) + 1, $2::jsonb, $3, $4::uuid FROM known HAVING NOT coalesce(bool_or(definition_digest = $3), false)
				RETURNING policy_id
			)
			SELECT policy_id::text FROM added UNION ALL SELECT policy_id::text FROM known WHERE definition_digest = $3`, sourceID, definition, compiled.Digest(), owner).Scan(policyID); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO carlina.source_processing_bindings AS rules (source_binding_id, purpose, active_policy_id, generation, activated_by)
		VALUES ($1::uuid, 'embedding', $2::uuid, 1, $3::uuid)
		ON CONFLICT (source_binding_id, purpose) DO UPDATE SET active_policy_id = excluded.active_policy_id, generation = rules.generation + 1`,
		sourceID, policyID, owner)
	return err
}

type searchSourceAuthority struct {
	SourceObjectID     string
	SourceGrantID      string
	ConnectorAccountID string
	SourceOwnerID      string
}

func insertSearchSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture embeddingFixture, suffix, sourceOwnerID string,
) searchSourceAuthority {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	result := searchSourceAuthority{SourceOwnerID: sourceOwnerID}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.test', $2, $2)
		RETURNING connector_account_id::text
	`, sourceOwnerID, "search-authority-"+suffix).Scan(&result.ConnectorAccountID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, nonce, ciphertext
		) VALUES ($1::uuid, 'app_password', repeat('n', 12)::bytea, repeat('c', 17)::bytea)
	`, result.ConnectorAccountID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text
	`, result.ConnectorAccountID, fixture.LibraryID).Scan(&result.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_grant_id, source_binding_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, media_type, etag, content_length
		) VALUES (
			$1::uuid, $1::uuid, $2::uuid, $3::uuid, $4, 'fileid', '/Photos/photo.jpg', 'photo.jpg',
			'image/jpeg', '"search-v1"', 128
		) RETURNING source_object_id::text
	`, result.SourceGrantID, result.ConnectorAccountID, fixture.LibraryID,
		"search-source-"+suffix).Scan(&result.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_grant_id, source_binding_id, connector_account_id, library_id, asset_id
		) VALUES ($1::uuid, $2::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)
	`, result.SourceObjectID, result.SourceGrantID, result.ConnectorAccountID,
		fixture.LibraryID, fixture.AssetIDs[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			source_object_id, source_binding_id, source_version, asset_id, library_id, materialization_job_id,
			state, cache_blob_id, revision_id, inspection_job_id, completed_at
		)
		SELECT file.source_object_id, file.source_binding_id, file.version, revision.asset_id, revision.library_id, revision.inspection_job_id,
			'cached', revision.blob_id, revision.revision_id, revision.inspection_job_id, clock_timestamp()
		FROM carlina.source_objects AS file, carlina.asset_revisions AS revision
		WHERE file.source_object_id = $1::uuid AND revision.revision_id = $2::uuid
	`, result.SourceObjectID, fixture.RevisionIDs[1]); err != nil {
		t.Fatal(err)
	}
	testsupport.Relist(t, transaction, fixture.AssetIDs[1])
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupSearchSourceCredentials(t, pool, result.ConnectorAccountID)
	return result
}

func cleanupSearchSourceCredentials(t *testing.T, pool *pgxpool.Pool, connectorAccountID string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			DELETE FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid`, connectorAccountID); err != nil {
			t.Errorf("cleanup search source credentials: %v", err)
		}
	})
}

// embeddingFixture is a library with two photos that have a medium preview.
type embeddingFixture struct {
	UserID      string
	LibraryID   string
	AssetIDs    []string
	RevisionIDs []string
	gallery     *testsupport.Gallery
}

func insertEmbeddingFixture(t *testing.T, _ context.Context, pool *pgxpool.Pool, suffix string) embeddingFixture {
	t.Helper()
	gallery := testsupport.NewGallery(t, pool, "embed."+suffix)
	fixture := embeddingFixture{UserID: gallery.UserID, LibraryID: gallery.LibraryID, gallery: gallery}
	for index := range 2 {
		sha := hexDigest(fmt.Sprintf("%s:%d", suffix, index))
		photo := gallery.AddPhoto(t, testsupport.Original{ObjectKey: "embed/" + sha, SHA256: sha, Bytes: 128, Width: 32, Height: 24})
		gallery.AddPreview(t, photo, "medium")
		fixture.AssetIDs = append(fixture.AssetIDs, photo.AssetID)
		fixture.RevisionIDs = append(fixture.RevisionIDs, photo.RevisionID)
	}
	return fixture
}

func hexDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
