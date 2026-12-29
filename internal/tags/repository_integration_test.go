//go:build integration

package tags

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type fixture struct {
	pool       *pgxpool.Pool
	gallery    *testsupport.Gallery
	repository *Repository
	actor      Actor
	libraryID  string
	photo      testsupport.Photo
	// seed is what every library begins with.
	seed TaxonomyStatus
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "tags")
	f := fixture{pool: pool, gallery: gallery, repository: repository, actor: Actor(gallery.SignIn(t, gallery.UserID)), libraryID: gallery.LibraryID,
		photo: gallery.AddPhoto(t, testsupport.Original{})}
	if f.seed, err = repository.TaxonomyStatus(t.Context(), f.actor, f.libraryID); err != nil {
		t.Fatal(err)
	}
	return f
}

// node returns the tag with this name that every library begins with.
func (f fixture) node(t *testing.T, label string) string {
	t.Helper()
	for _, node := range f.seed.Nodes {
		if node.Label == label {
			return node.ID
		}
	}
	t.Fatalf("a library does not begin with %s", label)
	return ""
}

// The rules that the database itself keeps, whatever a statement says.
func TestTheHistoryOfTheTagsOfALibraryStays(t *testing.T) {
	f := newFixture(t)
	ctx, pool, libraryID := t.Context(), f.pool, f.libraryID
	var generation int64
	var versionID string
	var nodes, roots int
	if err := pool.QueryRow(ctx, `SELECT generation,active_taxonomy_version_id::text,(SELECT count(*) FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id=s.active_taxonomy_version_id),(SELECT count(*) FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id=s.active_taxonomy_version_id AND n.parent_node_id IS NULL) FROM carlina.taxonomy_states s WHERE library_id=$1::uuid`, libraryID).Scan(&generation, &versionID, &nodes, &roots); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || nodes < 5 || roots != 5 {
		t.Fatalf("seed = generation=%d nodes=%d roots=%d, want complete default", generation, nodes, roots)
	}
	_, err := pool.Exec(ctx, `UPDATE carlina.taxonomy_versions SET operation='rename' WHERE taxonomy_version_id=$1::uuid`, versionID)
	assertPostgresCode(t, err, "55000")
	var nodeID string
	if err := pool.QueryRow(ctx, `SELECT node_id::text FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid LIMIT 1`, versionID).Scan(&nodeID); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `DELETE FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND node_id=$2::uuid`, versionID, nodeID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.taxonomy_versions WHERE taxonomy_version_id=$1::uuid`, versionID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.taxonomy_states WHERE library_id=$1::uuid`, libraryID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND node_id=$2::uuid`, versionID, nodeID)
	assertPostgresCode(t, err, "55000")

	other := testsupport.NewGallery(t, pool, "other-tags")
	_, err = pool.Exec(ctx, `INSERT INTO carlina.taxonomy_stable_nodes(library_id,node_id,node_key) VALUES($1::uuid,$2::uuid,'schema35-global-unique')`, other.LibraryID, nodeID)
	assertPostgresCode(t, err, "23505")
}

func TestAnExactRepeatOfATaxonomyCommandIsAReplay(t *testing.T) {
	f := newFixture(t)
	ctx, repository, actor, taxonomy, subjectID := t.Context(), f.repository, f.actor, f.seed, f.node(t, "subject")
	updated, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Pet", IdempotencyKey: "tags-repository-taxonomy"})
	if err != nil {
		t.Fatalf("create taxonomy child: %v", err)
	}
	if updated.Generation != taxonomy.Generation+1 || len(updated.Nodes) != len(taxonomy.Nodes)+1 {
		t.Fatalf("updated taxonomy = %+v", updated)
	}
	// An exact repeat is a replay, while a divergent body with the same key is
	// rejected instead of silently applying a second tree mutation.
	replay, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Pet", IdempotencyKey: "tags-repository-taxonomy"})
	if err != nil || !replay.Replayed {
		t.Fatalf("taxonomy replay = %+v, %v", replay, err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Different", IdempotencyKey: "tags-repository-taxonomy"}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("taxonomy divergent replay error = %v", err)
	}
}

func TestTaxonomyCardinalityAndCurrentTagVersionFences(t *testing.T) {
	f := newFixture(t)
	ctx, pool, repository, actor, taxonomy := t.Context(), f.pool, f.repository, f.actor, f.seed
	mediaID, sceneID, animalID := f.node(t, "media"), f.node(t, "scene"), f.node(t, "animal")
	first := f.tag(t, animalID, f.node(t, "nature"))
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyMove, NodeID: animalID, ParentNodeID: mediaID, IdempotencyKey: "cardinality-move-to-media"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("move multiple node into media = %v, want ErrInvalidInput", err)
	}
	unchangedTaxonomy, err := repository.TaxonomyStatus(ctx, actor, f.libraryID)
	if err != nil || unchangedTaxonomy.Generation != taxonomy.Generation {
		t.Fatalf("rejected move changed taxonomy = %+v, %v", unchangedTaxonomy, err)
	}
	moved, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyMove, NodeID: animalID, ParentNodeID: sceneID, IdempotencyKey: "cardinality-move-within-multiple"})
	if err != nil || moved.Generation != taxonomy.Generation+1 {
		t.Fatalf("equal-cardinality move = %+v, %v", moved, err)
	}

	// The set command cannot choose a stale historical taxonomy even when its
	// selected IDs would otherwise be syntactically valid.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.publishDirectTagRevision(t, tx, 2, taxonomy.VersionID, taxonomy.Generation, first)
	assertPostgresCode(t, tx.Commit(ctx), "23514")
}

func TestTaxonomySnapshotDirectSQLRejectsEmptyOrUnsafeCoverage(t *testing.T) {
	f := newFixture(t)
	ctx, pool, actor, taxonomy := t.Context(), f.pool, f.actor, f.seed

	// Version-level validation makes a zero-node historical row uncommittable,
	// even before an attacker attempts to point state at it.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	versionID := nextDirectTaxonomyVersionID(t, ctx, tx)
	publishDirectTaxonomyVersion(t, ctx, tx, actor, f.libraryID, versionID, taxonomy.Generation+100, taxonomy.VersionID, "direct-empty")
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	// A stable ID cannot be added independently of a complete successor
	// snapshot: the active state must keep covering every known stable node.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.taxonomy_stable_nodes(library_id,node_key) VALUES($1::uuid,$2)`, f.libraryID, "node.direct-orphan")
	if err != nil {
		t.Fatal(err)
	}
	assertPostgresCode(t, tx.Commit(ctx), "23514")
}

// The database checks a new list as a whole, whatever writes it.
func TestALibraryNeverGetsAWrongListOfTags(t *testing.T) {
	f := newFixture(t)
	for _, test := range []struct{ change, want string }{
		{`DELETE FROM next WHERE label = 'night'`, "each stable node exactly once"},
		{`UPDATE next SET deprecated = TRUE WHERE label = 'scene'`, "root facets"},
		{`UPDATE next SET cardinality = 'single' WHERE label = 'night'`, "cardinality is immutable"},
		{`UPDATE next SET slug = 'macro' WHERE label = 'night'`, "sibling slugs must be unique"},
		{`UPDATE next SET parent_node_id = (SELECT node_id FROM next WHERE label = 'page') WHERE label = 'document'`, "contains a cycle"},
		{`UPDATE next SET label = 'dusk' WHERE label = 'night'`, ""},
	} {
		err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			version := nextDirectTaxonomyVersionID(t, t.Context(), tx)
			for _, statement := range []string{
				`CREATE TEMP TABLE next ON COMMIT DROP AS SELECT * FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id = '` + f.seed.VersionID + `'`,
				test.change, `UPDATE next SET taxonomy_version_id = '` + version + `'`, `INSERT INTO carlina.taxonomy_version_nodes SELECT * FROM next`,
			} {
				if _, err := tx.Exec(t.Context(), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			publishDirectTaxonomyVersion(t, t.Context(), tx, f.actor, f.libraryID, version, f.seed.Generation+1, f.seed.VersionID, "direct")
			_, err := tx.Exec(t.Context(), `UPDATE carlina.taxonomy_states SET generation = generation + 1, active_taxonomy_version_id = $2::uuid WHERE library_id = $1::uuid`, f.libraryID, version)
			return err
		})
		if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, want %q", test.change, err, test.want)
		}
	}
}

func TestSchema34DirectSQLRejectsFalseProvenance(t *testing.T) {
	f := newFixture(t)
	ctx, pool, repository, actor, seed, subjectID := t.Context(), f.pool, f.repository, f.actor, f.seed, f.node(t, "subject")
	created, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: seed.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Provenance Child", IdempotencyKey: "provenance-create"})
	if err != nil {
		t.Fatal(err)
	}
	var laterNodeID string
	for _, node := range created.Nodes {
		if node.Label == "Provenance Child" {
			laterNodeID = node.ID
		}
	}
	if laterNodeID == "" {
		t.Fatal("created taxonomy node is missing")
	}
	// A normal restore proves the deferred validator accepts the documented
	// target clone plus later deprecated tombstone construction.
	restoredTaxonomy, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: created.Generation, Operation: TaxonomyRestore, RestoreVersionID: seed.VersionID, IdempotencyKey: "provenance-restore"})
	if err != nil {
		t.Fatalf("ordinary taxonomy restore: %v", err)
	}
	for _, node := range restoredTaxonomy.Nodes {
		if node.ID == laterNodeID && !node.Deprecated {
			t.Fatal("later taxonomy node was not restored as a tombstone")
		}
	}

	for _, invalid := range []struct {
		key              string
		operation        string
		predecessor      any
		restores         any
		forceLaterActive bool
	}{
		{"null-predecessor", "rename", nil, nil, false},
		{"nonadjacent-predecessor", "rename", seed.VersionID, nil, false},
		{"restore-without-target", "restore", restoredTaxonomy.VersionID, nil, false},
		{"nonrestore-with-target", "rename", restoredTaxonomy.VersionID, seed.VersionID, false},
		// This has a complete and structurally valid snapshot, but the later
		// node is not the required predecessor-copy tombstone.
		{"false-restore-content", "restore", restoredTaxonomy.VersionID, seed.VersionID, true},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		versionID := nextDirectTaxonomyVersionID(t, ctx, tx)
		copyDirectTaxonomySnapshot(t, ctx, tx, versionID, restoredTaxonomy.VersionID, invalid.forceLaterActive, laterNodeID)
		publishDirectTaxonomyVersionDetails(t, ctx, tx, actor, f.libraryID, versionID, restoredTaxonomy.Generation+1, invalid.operation, invalid.predecessor, invalid.restores, "provenance-"+invalid.key)
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}

	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE carlina.taxonomy_states SET generation=generation+1 WHERE library_id=$1::uuid`, []any{f.libraryID}},
		{`UPDATE carlina.taxonomy_states SET generation=1,active_taxonomy_version_id=$2::uuid WHERE library_id=$1::uuid`, []any{f.libraryID, seed.VersionID}},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, update.query, update.args...); err != nil {
			t.Fatal(err)
		}
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
	// A pre-existing valid revision cannot be used to manufacture a positive
	// tag state: the state machine must first record its zero-generation base.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	directTagID := f.publishDirectTagRevision(t, tx, 1, restoredTaxonomy.VersionID, restoredTaxonomy.Generation, nil)
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_states(asset_id,library_id,generation,head_user_tag_revision_id,active_user_tag_revision_id) VALUES($1::uuid,$2::uuid,1,$3::uuid,$3::uuid)`, f.photo.AssetID, f.libraryID, directTagID); err != nil {
		t.Fatal(err)
	}
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	first := f.tag(t, f.node(t, "animal"))
	head := f.tag(t)
	for _, invalid := range []struct {
		taxonomyID  string
		taxonomyGen int64
		supersedes  any
	}{
		{restoredTaxonomy.VersionID, restoredTaxonomy.Generation + 1, head},
		{restoredTaxonomy.VersionID, restoredTaxonomy.Generation, nil},
		{restoredTaxonomy.VersionID, restoredTaxonomy.Generation, first},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		f.publishDirectTagRevision(t, tx, 3, invalid.taxonomyID, invalid.taxonomyGen, invalid.supersedes)
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE carlina.user_tag_states SET generation=generation+1 WHERE asset_id=$1::uuid`, []any{f.photo.AssetID}},
		{`UPDATE carlina.user_tag_states SET generation=1,head_user_tag_revision_id=$2::uuid,active_user_tag_revision_id=$2::uuid WHERE asset_id=$1::uuid`, []any{f.photo.AssetID, first}},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, update.query, update.args...); err != nil {
			t.Fatal(err)
		}
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
}

func TestSchema34RejectsUnlinkedPublishedSuccessors(t *testing.T) {
	f := newFixture(t)
	ctx, pool, actor, taxonomy := t.Context(), f.pool, f.actor, f.seed
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	orphanVersionID := nextDirectTaxonomyVersionID(t, ctx, tx)
	copyDirectTaxonomySnapshot(t, ctx, tx, orphanVersionID, taxonomy.VersionID, false, "")
	publishDirectTaxonomyVersion(t, ctx, tx, actor, f.libraryID, orphanVersionID, taxonomy.Generation+1, taxonomy.VersionID, "orphan-successor")
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	head := f.tag(t)
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.publishDirectTagRevision(t, tx, 2, taxonomy.VersionID, taxonomy.Generation, head)
	assertPostgresCode(t, tx.Commit(ctx), "23514")
}

func TestTaxonomyRestoreAndAccessFences(t *testing.T) {
	f := newFixture(t)
	ctx, pool, repository, actor, taxonomy := t.Context(), f.pool, f.repository, f.actor, f.seed
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRestore, RestoreVersionID: "10000000-0000-4000-8000-000000000099", IdempotencyKey: "restore-missing"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("missing taxonomy restore = %v", err)
	}
	other := testsupport.NewGallery(t, pool, "other-tags")
	testsupport.Exec(t, pool, `INSERT INTO carlina.library_memberships (library_id, user_id, role) VALUES ($1::uuid, $2::uuid, 'owner')`, other.LibraryID, actor.UserID)
	var foreignVersion string
	if err := pool.QueryRow(ctx, `SELECT active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id = $1::uuid`, other.LibraryID).Scan(&foreignVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRestore, RestoreVersionID: foreignVersion, IdempotencyKey: "restore-foreign"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("foreign taxonomy restore = %v", err)
	}
	badCSRF := actor
	badCSRF.CSRFHash = strings.Repeat("d", 64)
	if _, err := repository.TaxonomyStatus(ctx, badCSRF, f.libraryID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad csrf taxonomy status = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='viewer' WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.libraryID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRestore, RestoreVersionID: taxonomy.VersionID, IdempotencyKey: "viewer-taxonomy"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("viewer taxonomy write = %v", err)
	}
}

func TestTaxonomyConcurrentIdenticalReplayAuditsOnce(t *testing.T) {
	f := newFixture(t)
	ctx, pool, repository, actor, taxonomy, subjectID := t.Context(), f.pool, f.repository, f.actor, f.seed, f.node(t, "subject")
	input := TaxonomyInput{LibraryID: f.libraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Concurrent", IdempotencyKey: "taxonomy-concurrent"}
	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			_, err := repository.ApplyTaxonomy(ctx, actor, input)
			results <- err
		}()
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("taxonomy concurrent replay = %v", err)
		}
	}
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='taxonomy.create'`, f.libraryID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("taxonomy audit count = %d, want one", auditCount)
	}
}

func nextDirectTaxonomyVersionID(t *testing.T, ctx context.Context, tx pgx.Tx) string {
	t.Helper()
	var versionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&versionID); err != nil {
		t.Fatal(err)
	}
	return versionID
}

func publishDirectTaxonomyVersion(t *testing.T, ctx context.Context, tx pgx.Tx, actor Actor, libraryID, versionID string, generation int64, predecessorID, key string) {
	t.Helper()
	publishDirectTaxonomyVersionDetails(t, ctx, tx, actor, libraryID, versionID, generation, "rename", predecessorID, nil, key)
}

func publishDirectTaxonomyVersionDetails(t *testing.T, ctx context.Context, tx pgx.Tx, actor Actor, libraryID, versionID string, generation int64, operation string, predecessorID, restoresID any, key string) {
	t.Helper()
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.taxonomy_versions(taxonomy_version_id,library_id,generation,operation,predecessor_version_id,restores_version_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3,$4,$5::uuid,$6::uuid,$7::uuid,$8::uuid,$9,$10,repeat('a',64))`, versionID, libraryID, generation, operation, predecessorID, restoresID, actor.UserID, actor.SessionID, "direct-taxonomy-"+key, key); err != nil {
		t.Fatal(err)
	}
}

func copyDirectTaxonomySnapshot(t *testing.T, ctx context.Context, tx pgx.Tx, versionID, sourceVersionID string, forceLaterActive bool, laterNodeID string) {
	t.Helper()
	query := `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT $1::uuid,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated FROM carlina.taxonomy_version_nodes source WHERE source.taxonomy_version_id=$2::uuid`
	args := []any{versionID, sourceVersionID}
	if forceLaterActive {
		query = `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT $1::uuid,library_id,node_id,parent_node_id,label,slug,cardinality,CASE WHEN source.node_id=$3::uuid THEN false ELSE deprecated END FROM carlina.taxonomy_version_nodes source WHERE source.taxonomy_version_id=$2::uuid`
		args = append(args, laterNodeID)
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

// tag gives the photo exactly these tags and returns the entry in its history.
func (f fixture) tag(t *testing.T, ids ...string) (head string) {
	t.Helper()
	if err := testsupport.GiveTags(t.Context(), f.pool, f.actor.UserID, f.actor.SessionID, f.photo.AssetID, ids...); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(t.Context(), `SELECT head_user_tag_revision_id::text FROM carlina.user_tag_states WHERE asset_id = $1::uuid`, f.photo.AssetID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	return head
}

func (f fixture) publishDirectTagRevision(t *testing.T, tx pgx.Tx, generation int64, taxonomyVersionID string, taxonomyGeneration int64, supersedesID any) (id string) {
	t.Helper()
	if err := tx.QueryRow(t.Context(), `
		INSERT INTO carlina.user_tag_revisions (asset_id, observed_revision_id, library_id, generation, taxonomy_version_id, taxonomy_generation,
			supersedes_revision_id, created_by_user_id, created_by_session_id, request_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6, $7::uuid, $8::uuid, $9::uuid, 'direct') RETURNING user_tag_revision_id::text`,
		f.photo.AssetID, f.photo.RevisionID, f.libraryID, generation, taxonomyVersionID, taxonomyGeneration, supersedesID, f.actor.UserID, f.actor.SessionID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func assertPostgresCode(t *testing.T, err error, want string) {
	t.Helper()
	var postgresErr *pgconn.PgError
	if !errors.As(err, &postgresErr) || postgresErr.Code != want {
		t.Fatalf("PostgreSQL error = %v, want code %s", err, want)
	}
}
