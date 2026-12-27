//go:build integration

package identity

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestCreateInitialLibraryAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	assertDerivativeOnboardingPresets(t, ctx, pool)
	recommendedDefinition, err := derivativepolicy.Build(recommendedDerivativePolicySelection())
	if err != nil {
		t.Fatal(err)
	}
	var existingUsers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&existingUsers); err != nil {
		t.Fatal(err)
	}
	if existingUsers != 0 {
		t.Skipf("onboarding integration requires an isolated database with no users; found %d", existingUsers)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	username := "admin." + suffix
	viewerUsername := "viewer." + suffix
	originalStoreKey := "onboarding-original-" + suffix
	derivativeStoreKey := "onboarding-derivative-" + suffix
	otherStoreKey := "onboarding-other-" + suffix
	otherLibraryKey := "onboarding-other-library-" + suffix
	requestPrefix := "onboarding-" + suffix
	password := []byte("onboarding integration password")
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.libraries WHERE library_key IN ($1, $2)`, initialLibraryKey, otherLibraryKey)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.audit_events WHERE request_id LIKE $1`, requestPrefix+"%")
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.users WHERE username IN ($1, $2)`, username, viewerUsername)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.stores WHERE backend_key IN ($1, $2, $3)`, originalStoreKey, derivativeStoreKey, otherStoreKey)
	})

	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{ManagedOriginalStoreKey: originalStoreKey, DerivativeStoreKey: derivativeStoreKey})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := repository.BootstrapAdmin(ctx, BootstrapInput{
		Username: username, DisplayName: "Onboarding Admin", Password: password,
	}, requestPrefix+"-bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	issuedOne, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-one", requestPrefix+"-login-one")
	if err != nil {
		t.Fatal(err)
	}
	issuedTwo, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-two", requestPrefix+"-login-two")
	if err != nil {
		t.Fatal(err)
	}
	sessionOne, err := repository.ResolveSession(ctx, issuedOne.Token)
	if err != nil {
		t.Fatal(err)
	}
	sessionTwo, err := repository.ResolveSession(ctx, issuedTwo.Token)
	if err != nil {
		t.Fatal(err)
	}

	// A conflicting pre-existing store must leave no library or second store
	// behind. The failed action is one rolled-back serializable transaction.
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 's3')`, originalStoreKey); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-bad-store"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting store CreateInitialLibrary() = %v, want conflict", err)
	}
	var librariesAfterConflict, derivativesAfterConflict int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.libraries),
			(SELECT count(*) FROM carlina.stores WHERE backend_key = $1)`, derivativeStoreKey).
		Scan(&librariesAfterConflict, &derivativesAfterConflict); err != nil {
		t.Fatal(err)
	}
	if librariesAfterConflict != 0 || derivativesAfterConflict != 0 {
		t.Fatalf("failed onboarding left libraries=%d derivative stores=%d", librariesAfterConflict, derivativesAfterConflict)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.stores WHERE backend_key = $1`, originalStoreKey); err != nil {
		t.Fatal(err)
	}

	type callResult struct {
		result OnboardingLibraryResult
		err    error
	}
	start := make(chan struct{})
	results := make(chan callResult, 2)
	var calls sync.WaitGroup
	for index, session := range []Session{sessionOne, sessionTwo} {
		index, session := index, session
		calls.Add(1)
		go func() {
			defer calls.Done()
			<-start
			result, callErr := repository.CreateInitialLibrary(ctx, session, CreateInitialLibraryInput{
				Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
			},
				requestPrefix+"-race-"+strconv.Itoa(index))
			results <- callResult{result: result, err: callErr}
		}()
	}
	close(start)
	calls.Wait()
	close(results)
	createdCount := 0
	var created OnboardingLibraryResult
	for result := range results {
		if result.err != nil {
			t.Fatalf("racing CreateInitialLibrary() = %v", result.err)
		}
		if result.result.Created {
			createdCount++
			created = result.result
		}
	}
	if createdCount != 1 || created.Membership.LibraryKey != initialLibraryKey ||
		created.Membership.Role != MembershipRoleOwner || created.Membership.LocationPrecision != "exact" {
		t.Fatalf("race results created=%d result=%+v", createdCount, created)
	}
	var libraryCount, activeOwnerCount int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.libraries),
			(SELECT count(*) FROM carlina.library_memberships WHERE user_id = $1::uuid AND state = 'active' AND role = 'owner')`, admin.ID).
		Scan(&libraryCount, &activeOwnerCount); err != nil {
		t.Fatal(err)
	}
	if libraryCount != 1 || activeOwnerCount != 1 {
		t.Fatalf("post-race topology libraries=%d active owners=%d", libraryCount, activeOwnerCount)
	}
	var selectedPolicyKey string
	var selectedPolicyVersion int
	if err := pool.QueryRow(ctx, `
		SELECT policy.policy_key, policy.version
		FROM carlina.libraries AS library
		JOIN carlina.derivative_policies AS policy ON policy.policy_id = library.derivative_policy_id
		WHERE library.library_id = $1::uuid`, created.Membership.LibraryID).
		Scan(&selectedPolicyKey, &selectedPolicyVersion); err != nil {
		t.Fatal(err)
	}
	if selectedPolicyKey != recommendedDefinition.Key || selectedPolicyVersion != derivativepolicy.Version {
		t.Fatalf("selected derivative policy = (%q, %d), want (%q, %d)",
			selectedPolicyKey, selectedPolicyVersion, recommendedDefinition.Key, derivativepolicy.Version)
	}

	replay, err := repository.CreateInitialLibrary(ctx, sessionOne, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-replay")
	if err != nil || replay.Created || replay.Membership != created.Membership {
		t.Fatalf("exact replay = %+v, %v; want unchanged %+v", replay, err, created.Membership)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, CreateInitialLibraryInput{
		Name: "Changed Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-changed-name"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed-name replay = %v, want conflict", err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: advancedJXLDerivativePolicySelection(),
	}, requestPrefix+"-changed-policy"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed-policy replay = %v, want conflict", err)
	}

	if _, err := repository.CreateLocalUser(ctx, admin.ID, CreateLocalUserInput{
		Username: viewerUsername, DisplayName: "Onboarding Viewer", SystemRole: SystemRoleUser, Password: password,
	}, requestPrefix+"-viewer"); err != nil {
		t.Fatal(err)
	}
	viewerIssued, err := repository.AuthenticateLocal(ctx, viewerUsername, password, "onboarding-viewer", requestPrefix+"-viewer-login")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, viewerIssued.Session, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-viewer-create"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin CreateInitialLibrary() = %v, want forbidden", err)
	}

	previousNow := repository.now
	repository.now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }
	if _, err := repository.CreateInitialLibrary(ctx, sessionOne, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-expired"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired session CreateInitialLibrary() = %v, want unauthenticated", err)
	}
	repository.now = previousNow
	revokedIssued, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-revoked", requestPrefix+"-revoked-login")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.RevokeSession(ctx, revokedIssued.Session, "test_cleanup", requestPrefix+"-revoke"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, revokedIssued.Session, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-revoked"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked session CreateInitialLibrary() = %v, want unauthenticated", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.users SET auth_revision = auth_revision + 1 WHERE user_id = $1::uuid`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateInitialLibrary(ctx, sessionTwo, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-stale-revision"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("stale revision CreateInitialLibrary() = %v, want unauthenticated", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local')`, otherStoreKey); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.libraries (library_key, name, original_store_id)
		SELECT $1, 'Other library', store_id FROM carlina.stores WHERE backend_key = $2`, otherLibraryKey, otherStoreKey); err == nil {
		t.Fatal("bare library insertion succeeded without a derivative-policy binding head")
	}
	currentAfterRevision, err := repository.AuthenticateLocal(ctx, username, password, "onboarding-current", requestPrefix+"-current-login")
	if err != nil {
		t.Fatal(err)
	}
	if replayed, err := repository.CreateInitialLibrary(ctx, currentAfterRevision.Session, CreateInitialLibraryInput{
		Name: "Photos", DerivativePolicy: recommendedDerivativePolicySelection(),
	}, requestPrefix+"-post-guard-replay"); err != nil || replayed.Created {
		t.Fatalf("post-guard replay = (%+v, %v), want existing initial library", replayed, err)
	}

	var auditSessionID, auditRequestID, auditSubjectID, auditMode, auditDigest, auditKey string
	if err := pool.QueryRow(ctx, `
		SELECT actor_session_id::text, request_id, subject_id,
			details ->> 'derivative_policy_mode', details ->> 'derivative_policy_digest',
			details ->> 'derivative_policy_key'
		FROM carlina.audit_events
		WHERE event_type = 'identity.initial_library_created'
		ORDER BY created_at DESC, event_id DESC
		LIMIT 1`).Scan(&auditSessionID, &auditRequestID, &auditSubjectID, &auditMode, &auditDigest, &auditKey); err != nil {
		t.Fatal(err)
	}
	if (auditSessionID != sessionOne.ID && auditSessionID != sessionTwo.ID) ||
		(auditRequestID != requestPrefix+"-race-0" && auditRequestID != requestPrefix+"-race-1") || auditSubjectID != created.Membership.LibraryID {
		t.Fatalf("creation audit session=%q request=%q subject=%q", auditSessionID, auditRequestID, auditSubjectID)
	}
	if auditMode != string(derivativepolicy.SelectionRecommended) || auditDigest != recommendedDefinition.Digest || auditKey != recommendedDefinition.Key {
		t.Fatalf("creation audit policy = (%q, %q, %q), want (%q, %q, %q)",
			auditMode, auditDigest, auditKey, derivativepolicy.SelectionRecommended, recommendedDefinition.Digest, recommendedDefinition.Key)
	}
}

func recommendedDerivativePolicySelection() DerivativePolicySelection {
	return DerivativePolicySelection{Mode: derivativepolicy.SelectionRecommended}
}

func advancedJXLDerivativePolicySelection() DerivativePolicySelection {
	return DerivativePolicySelection{
		Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJXL,
		JPEGCompatibility: derivativepolicy.JPEGOnDemand,
		FallbackFormats:   []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityMaximum,
	}
}

type derivativeRecipeExpectation struct {
	width        int
	height       int
	fit          string
	allowUpscale bool
	sortOrder    int
}

type derivativeFormatExpectation struct {
	mediaType   string
	extension   string
	quality     int
	effort      int
	lossless    bool
	progressive bool
	sortOrder   int
}

type derivativePresetExpectation struct {
	policyID string
	name     string
	digest   string
	formats  map[string]derivativeFormatExpectation
}

func assertDerivativeOnboardingPresets(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	presets := map[string]derivativePresetExpectation{
		"storage_saver": {
			policyID: "ca710101-0000-4000-8000-000000000001", name: "Storage saver",
			digest:  "88bd97b1fc31a832c573b4b35c8d003489b5ddacfce9048aa3ad5c6006bfa0a4",
			formats: derivativePresetFormats(75, 6, 45, 5, 80),
		},
		"jxl_first": {
			policyID: "ca710102-0000-4000-8000-000000000001", name: "JXL first",
			digest:  "166eaf41ce8a597ecd32d49f7732467968bb9676cab04561fb8af78e5ac91388",
			formats: derivativePresetFormats(90, 8, 55, 6, 88),
		},
		"maximum_quality": {
			policyID: "ca710103-0000-4000-8000-000000000001", name: "Maximum quality",
			digest:  "b088f6b7a318957bec373eadd5f67d31709c4c250bd3ee72f892b28a0b6270ea",
			formats: derivativePresetFormats(95, 9, 70, 8, 95),
		},
	}
	recipes := map[string]derivativeRecipeExpectation{
		"micro":     {width: 96, height: 96, fit: "cover", allowUpscale: false, sortOrder: 10},
		"dense":     {width: 320, height: 320, fit: "cover", allowUpscale: false, sortOrder: 20},
		"catalogue": {width: 768, height: 768, fit: "contain", allowUpscale: false, sortOrder: 30},
		"tile":      {width: 768, height: 768, fit: "cover", allowUpscale: false, sortOrder: 40},
		"screen":    {width: 1440, height: 1440, fit: "contain", allowUpscale: false, sortOrder: 50},
		"lightbox":  {width: 2560, height: 2560, fit: "contain", allowUpscale: false, sortOrder: 60},
		"zoom":      {width: 4096, height: 4096, fit: "contain", allowUpscale: false, sortOrder: 70},
	}
	for preset, want := range presets {
		var policyID, name, digest string
		if err := pool.QueryRow(ctx, `
			SELECT policy_id::text, name, definition_digest
			FROM carlina.derivative_policies
			WHERE policy_key = $1 AND version = 1`, string(preset)).Scan(&policyID, &name, &digest); err != nil {
			t.Fatalf("load %s policy root: %v", preset, err)
		}
		if policyID != want.policyID || name != want.name || digest != want.digest {
			t.Fatalf("%s policy root = (%q, %q, %q), want (%q, %q, %q)",
				preset, policyID, name, digest, want.policyID, want.name, want.digest)
		}

		gotRecipes := make(map[string]derivativeRecipeExpectation, len(recipes))
		rows, err := pool.Query(ctx, `
			SELECT recipe_key, width, height, fit, allow_upscale, sort_order
			FROM carlina.derivative_recipes
			WHERE policy_id = $1::uuid`, policyID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var key string
			var got derivativeRecipeExpectation
			if err := rows.Scan(&key, &got.width, &got.height, &got.fit, &got.allowUpscale, &got.sortOrder); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			gotRecipes[key] = got
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if len(gotRecipes) != len(recipes) {
			t.Fatalf("%s recipes = %d, want %d", preset, len(gotRecipes), len(recipes))
		}
		for key, expected := range recipes {
			if gotRecipes[key] != expected {
				t.Fatalf("%s recipe %s = %+v, want %+v", preset, key, gotRecipes[key], expected)
			}
		}

		gotFormats := make(map[string]derivativeFormatExpectation, len(want.formats))
		rows, err = pool.Query(ctx, `
			SELECT format_key, media_type, file_extension, quality, COALESCE(effort, -1), lossless, progressive, sort_order
			FROM carlina.derivative_formats
			WHERE policy_id = $1::uuid`, policyID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var key string
			var got derivativeFormatExpectation
			if err := rows.Scan(&key, &got.mediaType, &got.extension, &got.quality, &got.effort, &got.lossless, &got.progressive, &got.sortOrder); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			gotFormats[key] = got
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if len(gotFormats) != len(want.formats) {
			t.Fatalf("%s formats = %d, want %d", preset, len(gotFormats), len(want.formats))
		}
		for key, expected := range want.formats {
			if gotFormats[key] != expected {
				t.Fatalf("%s format %s = %+v, want %+v", preset, key, gotFormats[key], expected)
			}
		}

		gotVariants := make(map[string]string, len(recipes)*len(want.formats))
		rows, err = pool.Query(ctx, `
			SELECT recipe.recipe_key, format.format_key, variant.generation_mode, variant.priority
			FROM carlina.derivative_variants AS variant
			JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id = variant.recipe_id
			JOIN carlina.derivative_formats AS format ON format.format_id = variant.format_id
			WHERE variant.policy_id = $1::uuid`, policyID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var recipeKey, formatKey, mode string
			var priority int
			if err := rows.Scan(&recipeKey, &formatKey, &mode, &priority); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if priority != derivativeVariantPriority(recipeKey) {
				rows.Close()
				t.Fatalf("%s %s/%s priority = %d, want %d", preset, recipeKey, formatKey, priority, derivativeVariantPriority(recipeKey))
			}
			gotVariants[recipeKey+"/"+formatKey] = mode
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if len(gotVariants) != len(recipes)*len(want.formats) {
			t.Fatalf("%s variants = %d, want %d", preset, len(gotVariants), len(recipes)*len(want.formats))
		}
		for recipeKey := range recipes {
			for formatKey := range want.formats {
				pair := recipeKey + "/" + formatKey
				wantMode := derivativePresetGenerationMode(preset, recipeKey, formatKey)
				if gotVariants[pair] != wantMode {
					t.Fatalf("%s variant %s = %q, want %q", preset, pair, gotVariants[pair], wantMode)
				}
			}
		}
	}
}

func derivativePresetFormats(jxlQuality, jxlEffort, avifQuality, avifEffort, jpegQuality int) map[string]derivativeFormatExpectation {
	return map[string]derivativeFormatExpectation{
		"jxl":  {mediaType: "image/jxl", extension: "jxl", quality: jxlQuality, effort: jxlEffort, lossless: false, progressive: false, sortOrder: 10},
		"avif": {mediaType: "image/avif", extension: "avif", quality: avifQuality, effort: avifEffort, lossless: false, progressive: false, sortOrder: 20},
		"jpeg": {mediaType: "image/jpeg", extension: "jpg", quality: jpegQuality, effort: -1, lossless: false, progressive: true, sortOrder: 30},
	}
}

func derivativePresetGenerationMode(preset, recipeKey, formatKey string) string {
	switch preset {
	case "storage_saver":
		if formatKey == "jpeg" && (recipeKey == "micro" || recipeKey == "dense" || recipeKey == "catalogue") {
			return "eager"
		}
	case "jxl_first":
		if (formatKey == "jxl" || formatKey == "jpeg") && (recipeKey == "micro" || recipeKey == "dense" || recipeKey == "catalogue") {
			return "eager"
		}
		if formatKey == "jxl" && (recipeKey == "tile" || recipeKey == "screen" || recipeKey == "lightbox") {
			return "background"
		}
	case "maximum_quality":
		if recipeKey == "micro" || recipeKey == "dense" || recipeKey == "catalogue" {
			return "eager"
		}
		if recipeKey == "tile" || recipeKey == "screen" || recipeKey == "lightbox" {
			return "background"
		}
		if recipeKey == "zoom" {
			return "lazy"
		}
	}
	return "on_demand"
}

func derivativeVariantPriority(recipeKey string) int {
	switch recipeKey {
	case "micro":
		return 30
	case "dense":
		return 25
	case "catalogue":
		return 20
	case "tile":
		return 5
	default:
		return 0
	}
}
