//go:build integration

package analysis

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type directTestTransport struct{}

func (directTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Host {
	case "oauth2.googleapis.com":
		body = `{"access_token":"synthetic-token","token_type":"Bearer","expires_in":3600}`
	case "aiplatform.googleapis.com":
		vector := make([]int, 128)
		vector[0] = 1
		b, _ := json.Marshal(map[string]any{"embedding": map[string]any{"values": vector}})
		body = string(b)
	default:
		return nil, fmt.Errorf("unexpected test host")
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

type directTestInput struct {
	Service
	repo *Repository
}

func (s directTestInput) Input(ctx context.Context, actor Actor, input InputRequest) (Image, error) {
	ticket, err := s.repo.AuthorizeInput(ctx, actor, input)
	if err != nil {
		return Image{}, err
	}
	return Image{ItemID: input.ItemID, SHA256: ticket.SHA256, Width: ticket.Width, Height: ticket.Height, Data: []byte("synthetic image")}, nil
}
func directTestFixture(t *testing.T, n int) (*analysisFixture, *directService) {
	t.Helper()
	f := newAnalysisFixture(t, n)
	cipher, err := identity.NewCredentialCipher("direct-test-key", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	jr, err := jobs.New(f.pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ks, err := credentialkeys.NewService(f.pool, jr, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err = ks.Synchronize(f.ctx); err != nil {
		t.Fatalf("fixture synchronize: %v", err)
	}
	settingsRepo, err := settings.NewRepository(f.pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	searchRepo, err := search.NewRepository(f.pool, jr)
	if err != nil {
		t.Fatal(err)
	}
	const build = "direct.integration.v1"
	runtimeSvc, err := runtimeconfig.NewService(settingsRepo, searchRepo, build)
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	credential, _ := json.Marshal(map[string]string{"type": "service_account", "project_id": "carlina-test-project", "private_key_id": "test-key", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})), "client_email": "test@carlina-test-project.iam.gserviceaccount.com", "token_uri": "https://oauth2.googleapis.com/token"})
	clear(pk)
	const providerKey = "direct-test-vertex"
	slotHash := sha256.Sum256([]byte("carlina.embedding-runtime.slot.v1\x00" + providerKey))
	slotKey := "embedding.provider." + hex.EncodeToString(slotHash[:])
	encodedVector := make([]byte, 128*4)
	binary.LittleEndian.PutUint32(encodedVector, 100000)
	fingerprint := sha256.Sum256(encodedVector)
	attestation := hex.EncodeToString(fingerprint[:])
	space := providers.SpaceConfig{Key: "direct-test-space", Version: 1, DisplayName: "Synthetic test space", ModelID: "gemini-embedding-2", ModelRevision: "synthetic-test-v1", Dimension: 128, NativeDimension: 128, AdapterContract: "direct-test-v1", Preprocessing: json.RawMessage(`{"test":true}`), InputRecipeKey: "catalogue", InputFormatKey: "jpeg", AttestationText: "synthetic", AttestationSHA256: attestation, AttestationImageSHA256: attestation}
	config := providers.ProviderConfig{Key: providerKey, Kind: search.ProviderVertex, DisplayName: "Synthetic Vertex", Location: "global", RequestTimeout: "1m0s", MaxImageBytes: 16 << 20, Spaces: []providers.SpaceConfig{space}}
	manifest := providers.Manifest{Version: 1, Generation: 1, Providers: []providers.ProviderConfig{config}}
	registry, err := providers.NewRegistryWithCredentials(manifest, []providers.ProviderCredential{{ProviderKey: providerKey, Kind: search.ProviderVertex, VertexServiceAccountJSON: append([]byte(nil), credential...)}})
	if err != nil {
		t.Fatal(err)
	}
	if err = providers.SetIntegrationHTTPTransport(registry, directTestTransport{}); err != nil {
		t.Fatal(err)
	}
	_, ps, spaces := registry.Definitions()
	def := spaces[0]
	sd := search.Space{ProviderKey: providerKey, ProviderKind: search.ProviderVertex, ProviderConfigDigest: ps[0].ConfigDigest, Key: def.Key, Version: def.Version, DisplayName: def.DisplayName, ModelID: def.ModelID, ModelRevision: def.ModelRevision, Dimension: def.Dimension, NativeDimension: def.NativeDimension, AdapterContract: def.AdapterContract, PreprocessingDigest: def.PreprocessingDigest, InputRecipeKey: def.InputRecipeKey, InputFormatKey: def.InputFormatKey, DefinitionDigest: def.DefinitionDigest}
	if probe := registry.Probe(f.ctx, sd); !probe.Healthy {
		t.Fatalf("synthetic provider probe failed: %s", probe.Code)
	}
	definitionDigest, err := search.DefinitionSetDigest(ps, spaces)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := settingsRepo.StageRuntimeImport(f.ctx, f.fx.Actor.UserID, settings.StageRuntimeImportInput{SchemaVersion: runtimeconfig.SchemaVersion, Slots: []settings.RuntimeImportSecretSlotInput{{Key: slotKey, Purpose: "embedding.runtime.vertex", Kind: "service_account", Plaintext: credential}}, BuildDocument: func(slots map[string]string) (settings.CanonicalDocument, error) {
		return runtimeconfig.CanonicalizeDocument(runtimeconfig.Document{Domain: runtimeconfig.DocumentDomain, SchemaVersion: runtimeconfig.SchemaVersion, Providers: []runtimeconfig.Provider{{Key: providerKey, Kind: search.ProviderVertex, DisplayName: config.DisplayName, Location: config.Location, RequestTimeout: config.RequestTimeout, MaxImageBytes: config.MaxImageBytes, CredentialSlotID: slots[slotKey], Spaces: []runtimeconfig.Space{{Key: space.Key, Version: space.Version, DisplayName: space.DisplayName, ModelID: space.ModelID, ModelRevision: space.ModelRevision, Dimension: space.Dimension, NativeDimension: space.NativeDimension, AdapterContract: space.AdapterContract, Preprocessing: space.Preprocessing, InputRecipeKey: space.InputRecipeKey, InputFormatKey: space.InputFormatKey, AttestationText: space.AttestationText, AttestationSHA256: space.AttestationSHA256, AttestationImageSHA256: space.AttestationImageSHA256}}}}})
	}}, "direct-fixture-stage")
	clear(credential)
	if err != nil {
		t.Fatalf("fixture stage: %v", err)
	}
	validation, err := settingsRepo.RecordValidation(f.ctx, f.fx.Actor.UserID, settings.RecordValidationInput{RevisionID: staged.Revision.ID, AdapterBuild: build, Status: "ok", DefinitionSetDigest: definitionDigest, Details: settings.ValidationDetails{Code: "runtime.ready"}}, "direct-fixture-validation")
	if err != nil {
		t.Fatalf("fixture record validation: %v", err)
	}
	var generation int64
	if err = f.pool.QueryRow(f.ctx, `SELECT runtime_configuration_activation_generation FROM carlina.installation WHERE singleton`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err = runtimeSvc.Activate(f.ctx, f.fx.Actor.UserID, f.fx.Actor.SessionID, generation, staged.Revision.ID, validation.ID, "synthetic fixture", "direct-fixture-activate"); err != nil {
		t.Fatalf("fixture activate: %v", err)
	}
	resolver, err := runtimeconfig.NewResolver(settingsRepo, build)
	if err != nil {
		t.Fatal(err)
	}
	shared := directTestInput{Service: &service{Repository: f.repo}, repo: f.repo}
	out, err := NewDirectService(f.repo, shared, resolver, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s := out.(*directService)
	s.generate = func(context.Context, runtimeconfig.Snapshot, string, string, providers.VisionRequest) (providers.VisionResponse, error) {
		return providers.VisionResponse{Components: json.RawMessage(`{"caption":{"status":"ok","text":"synthetic searchable text"}}`), UsageKnown: true, Usage: providers.VisionUsage{PromptTokens: 12, TotalTokens: 12}, ModelVersion: "test-version"}, nil
	}
	return f, s
}
func directReadFixture(t *testing.T) (*analysisFixture, *directService, Run) {
	t.Helper()
	f, s := directTestFixture(t, 2)
	created, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "direct-read", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	// Validate fixture through its consumer before making assertions about reads.
	for range f.assets {
		if err = s.directWorkerRun(f.ctx, "test-worker", created.Run.ID); err != nil {
			t.Fatal(err)
		}
	}
	return f, s, created.Run
}

func TestDirectHumanResultsRemainAfterRevocation(t *testing.T) {
	f, s, run := directReadFixture(t)
	page, err := s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("initial page=%+v err=%v", page, err)
	}
	human := f.human()
	human.CSRFHash = strings.Repeat("0", 64)
	if _, err = s.Results(f.ctx, human, ResultsInput{RunID: run.ID}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("forged CSRF = %v", err)
	}
	var directAccess string
	if err = f.pool.QueryRow(f.ctx, `SELECT access_id::text FROM carlina.analysis_runs WHERE run_id=$1::uuid`, run.ID).Scan(&directAccess); err != nil {
		t.Fatal(err)
	}
	if _, err = f.repo.RevokeAccess(f.ctx, f.fx.Actor.UserID, directAccess); err != nil {
		t.Fatal(err)
	}
	page, err = s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID, Limit: 1, Cursor: page.NextCursor})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("revoked grant page=%+v err=%v", page, err)
	}
	hits, err := s.Search(f.ctx, f.human(), SearchInput{RunID: run.ID, Query: "searchable"})
	if err != nil || len(hits.Hits) != 2 {
		t.Fatalf("revoked grant search=%+v err=%v", hits, err)
	}
}

func TestDirectHumanCursorAndMembership(t *testing.T) {
	f, s, run := directReadFixture(t)
	first, err := s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID, Limit: 1})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("page=%+v err=%v", first, err)
	}
	replacement := "corrected distinct caption"
	_, err = f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: first.Items[0].AssetID, RevisionID: first.Items[0].RevisionID, RequestKey: "direct-review", CaptionOverride: &replacement})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID, Limit: 1, Cursor: first.NextCursor}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale cursor = %v", err)
	}
	hits, err := s.Search(f.ctx, f.human(), SearchInput{RunID: run.ID, Query: "corrected"})
	if err != nil || len(hits.Hits) != 1 {
		t.Fatalf("override search=%+v err=%v", hits, err)
	}
	_, err = f.pool.Exec(f.ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.fx.LibraryID, f.fx.Actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("revoked membership = %v", err)
	}
}
func TestDirectObservationBoundToReceiptAndImmutable(t *testing.T) {
	f, _, run := directReadFixture(t)
	var batchID, itemID, token string
	err := f.pool.QueryRow(f.ctx, `SELECT bi.batch_id::text,bi.item_id::text,bi.lease_token::text FROM carlina.analysis_batch_items bi WHERE bi.run_id=$1::uuid ORDER BY bi.item_id LIMIT 1`, run.ID).Scan(&batchID, &itemID, &token)
	if err != nil {
		t.Fatal(err)
	}
	b := Batch{ID: batchID}
	item := Item{ID: itemID, LeaseToken: token}
	response := providers.VisionResponse{UsageKnown: true}
	if err = f.repo.directObservation(f.ctx, run.ID, b, item, 4, response, "ok"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate observation = %v", err)
	}
	item.LeaseToken = "00000000-0000-4000-8000-000000000001"
	if err = f.repo.directObservation(f.ctx, run.ID, b, item, 4, response, "ok"); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong lease = %v", err)
	}
	tx, err := begin(f.ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	out, err := directLoad(f.ctx, tx, run.ID)
	end(tx)
	if err != nil || out.Usage.ObservedCalls != 2 || out.Usage.KnownResponses != 2 || out.Usage.PromptTokens != 24 {
		t.Fatalf("usage=%+v err=%v", out.Usage, err)
	}
}
func TestDirectHumanReadsHideReplacedRevisionAndIgnoreMissingDerivative(t *testing.T) {
	f, s, run := directReadFixture(t)
	_, err := f.pool.Exec(f.ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=(SELECT blob_id FROM carlina.derivatives WHERE derivative_id=$1::uuid)`, f.derivatives[0])
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("missing cache results=%+v err=%v", page, err)
	}
	_, err = f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=NULL WHERE asset_id=$1::uuid`, f.assets[0])
	if err != nil {
		t.Fatal(err)
	}
	page, err = s.Results(f.ctx, f.human(), ResultsInput{RunID: run.ID})
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID == f.assets[0] {
		t.Fatalf("hidden revision results=%+v err=%v", page, err)
	}
	hits, err := s.Search(f.ctx, f.human(), SearchInput{RunID: run.ID, Query: "searchable"})
	if err != nil || len(hits.Hits) != 1 || hits.Hits[0].AssetID == f.assets[0] {
		t.Fatalf("hidden revision search=%+v err=%v", hits, err)
	}
}

func TestDirectCreateConcurrentIdempotency(t *testing.T) {
	f, s := directTestFixture(t, 1)
	input := DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "concurrent", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true}
	var before int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.analysis_access_grants WHERE library_id=$1::uuid`, f.fx.LibraryID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	ids := make(chan string, 6)
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() { defer wg.Done(); v, e := s.Create(f.ctx, f.human(), input); ids <- v.Run.ID; errs <- e }()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	first := ""
	for id := range ids {
		if first == "" {
			first = id
		}
		if id == "" || id != first {
			t.Fatal("concurrent replay diverged")
		}
	}
	replay, err := s.Create(f.ctx, f.human(), input)
	if err != nil || replay.Run.ID != first {
		t.Fatalf("lost-response replay = %v", err)
	}
	input.MediaResolution = "low"
	if _, err = s.Create(f.ctx, f.human(), input); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed payload = %v", err)
	}
	var grants, jobsCount, bindings int
	if err = f.pool.QueryRow(f.ctx, `SELECT (SELECT count(*) FROM carlina.analysis_access_grants WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.analysis_run_items WHERE run_id=$2::uuid),(SELECT count(*) FROM carlina.analysis_direct_bindings WHERE library_id=$1::uuid AND request_key='concurrent')`, f.fx.LibraryID, first).Scan(&grants, &jobsCount, &bindings); err != nil {
		t.Fatal(err)
	}
	if grants != before+1 || jobsCount != 1 || bindings != 1 {
		t.Fatalf("atomic receipts %d %d %d", grants, jobsCount, bindings)
	}
}
func TestDirectRejectsRetrofittingPassiveRun(t *testing.T) {
	f, _, direct := directReadFixture(t)
	passive, err := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: "passive-old", AssetIDs: f.assets, Model: "gemini-3.8-flash"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.pool.Exec(f.ctx, `INSERT INTO carlina.analysis_direct_bindings(run_id,library_id,user_id,request_key,request_digest,revision_id,activation_generation,runtime_digest,definition_set_digest,adapter_build,provider_key,provider_digest,model_id,media_resolution,max_output_tokens) SELECT $1::uuid,library_id,user_id,'retrofit',request_digest,revision_id,activation_generation,runtime_digest,definition_set_digest,adapter_build,provider_key,provider_digest,model_id,media_resolution,max_output_tokens FROM carlina.analysis_direct_bindings WHERE run_id=$2::uuid`, passive.ID, direct.ID)
	if err == nil {
		t.Fatal("retrofitted a previous passive run")
	}
}
func TestDirectWorkerCancellationDoesNotPublish(t *testing.T) {
	f, s := directTestFixture(t, 1)
	run, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "cancel-worker", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	s.generate = func(ctx context.Context, _ runtimeconfig.Snapshot, _, _ string, _ providers.VisionRequest) (providers.VisionResponse, error) {
		close(started)
		<-ctx.Done()
		return providers.VisionResponse{}, ctx.Err()
	}
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- s.directWorkerRun(ctx, "cancel-worker", run.Run.ID) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("worker did not reach provider")
	}
	cancel()
	<-done
	var results int
	if err = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.analysis_component_results WHERE run_id=$1::uuid`, run.Run.ID).Scan(&results); err != nil {
		t.Fatal(err)
	}
	if results != 0 {
		t.Fatal("cancelled worker published")
	}
}

func TestDirectProviderDriftFencesClaimInputAndSubmit(t *testing.T) {
	f, s := directTestFixture(t, 1)
	run, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "provider-drift", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := begin(f.ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	actor, err := directActor(f.ctx, tx, run.Run.ID)
	end(tx)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.shared.Claim(f.ctx, actor, ClaimInput{RunID: run.Run.ID, RequestKey: "drift-first", WorkerID: "test", Limit: 1})
	if err != nil || len(batch.Items) != 1 {
		t.Fatalf("initial claim = %v", err)
	}
	item := batch.Items[0]
	if _, err = f.pool.Exec(f.ctx, `UPDATE carlina.embedding_provider_profiles SET config_digest=repeat('f',64) WHERE provider_key='direct-test-vertex'`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.shared.Claim(f.ctx, actor, ClaimInput{RunID: run.Run.ID, RequestKey: "drift-next", WorkerID: "test", Limit: 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale claim = %v", err)
	}
	if _, err = s.shared.Input(f.ctx, actor, InputRequest{RunID: run.Run.ID, BatchID: batch.ID, ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale input = %v", err)
	}
	if _, err = s.shared.Submit(f.ctx, actor, submissionFor(batch, "drift-submit", "private output")); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale submit = %v", err)
	}
}

func TestDirectRevisionDriftFencesInputAndSubmit(t *testing.T) {
	f, s := directTestFixture(t, 1)
	run, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "revision-drift", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := begin(f.ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	actor, err := directActor(f.ctx, tx, run.Run.ID)
	end(tx)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.shared.Claim(f.ctx, actor, ClaimInput{RunID: run.Run.ID, RequestKey: "revision-claim", WorkerID: "test", Limit: 1})
	if err != nil || len(batch.Items) != 1 {
		t.Fatalf("initial claim = %v", err)
	}
	item := batch.Items[0]
	if _, err = f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=NULL WHERE asset_id=$1::uuid`, f.assets[0]); err != nil {
		t.Fatal(err)
	}
	if _, err = s.shared.Input(f.ctx, actor, InputRequest{RunID: run.Run.ID, BatchID: batch.ID, ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256}); err == nil {
		t.Fatal("stale revision input succeeded")
	}
	if _, err = s.shared.Submit(f.ctx, actor, submissionFor(batch, "stale-revision-submit", "must not publish")); err == nil {
		t.Fatal("stale revision published")
	}
}
func TestDirectHumanCancelFencesLiveSharedSubmission(t *testing.T) {
	f, s := directTestFixture(t, 1)
	run, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "cancel-human", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := begin(f.ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	actor, err := directActor(f.ctx, tx, run.Run.ID)
	end(tx)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.shared.Claim(f.ctx, actor, ClaimInput{RunID: run.Run.ID, RequestKey: "cancel-claim", WorkerID: "test", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	human := f.human()
	human.CSRFHash = strings.Repeat("0", 64)
	if _, err = s.Cancel(f.ctx, human, RunCommand{RunID: run.Run.ID}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("forged cancel = %v", err)
	}
	if _, err = s.Cancel(f.ctx, f.human(), RunCommand{RunID: run.Run.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.shared.Submit(f.ctx, actor, submissionFor(batch, "after-cancel", "must not publish")); err == nil {
		t.Fatal("cancelled batch published")
	}
}

func TestDirectVisionRequestContainsFrozenNodeDefinitions(t *testing.T) {
	f, s := directTestFixture(t, 1)
	created, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "instructions", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Tags}})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := s.Manifest(f.ctx, f.human(), created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Nodes) == 0 {
		t.Fatal("fixture has no frozen nodes")
	}
	called := false
	s.generate = func(ctx context.Context, _ runtimeconfig.Snapshot, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
		called = true
		if request.AuthorizeEgress == nil {
			t.Fatal("missing authority callback")
		}
		if err := request.AuthorizeEgress(ctx); err != nil {
			return providers.VisionResponse{}, err
		}
		for _, node := range manifest.Nodes {
			encoded, e := json.Marshal(node)
			if e != nil {
				t.Fatal(e)
			}
			if !strings.Contains(request.Instructions, string(encoded)) {
				t.Fatalf("frozen node definition absent: %s", node.Key)
			}
		}
		for _, privateFact := range []string{"private-test-name.jpg", f.assets[0], f.revisions[0], f.fx.LibraryID, f.fx.Actor.UserID} {
			if strings.Contains(request.Instructions, privateFact) {
				t.Fatal("private source facts present")
			}
		}
		return providers.VisionResponse{Components: json.RawMessage(`{"tags":{"status":"ok","assertions":[]}}`)}, nil
	}
	if err = s.directWorkerRun(f.ctx, "instruction-worker", created.Run.ID); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("provider not called")
	}
}

func TestDirectEgressRechecksActivationAfterTokenDelay(t *testing.T) {
	f, s := directTestFixture(t, 1)
	created, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "egress-drift", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("direct-test-key", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	ring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	settingsRepo, err := settings.NewRepository(f.pool, ring)
	if err != nil {
		t.Fatal(err)
	}
	jr, err := jobs.New(f.pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	searchRepo, err := search.NewRepository(f.pool, jr)
	if err != nil {
		t.Fatal(err)
	}
	runtimeSvc, err := runtimeconfig.NewService(settingsRepo, searchRepo, "direct.integration.v1")
	if err != nil {
		t.Fatal(err)
	}
	var generation, validation int64
	var revision string
	if err = f.pool.QueryRow(f.ctx, `SELECT i.runtime_configuration_activation_generation,i.runtime_configuration_revision_id::text,a.validation_id FROM carlina.installation i JOIN carlina.runtime_configuration_activations a ON a.activation_generation=i.runtime_configuration_activation_generation WHERE i.singleton`).Scan(&generation, &revision, &validation); err != nil {
		t.Fatal(err)
	}
	checked, dispatched := false, false
	s.generate = func(ctx context.Context, _ runtimeconfig.Snapshot, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
		if _, e := runtimeSvc.Activate(ctx, f.fx.Actor.UserID, f.fx.Actor.SessionID, generation, revision, validation, "synthetic reactivation", "direct-egress-reactivate"); e != nil {
			return providers.VisionResponse{}, e
		}
		if request.AuthorizeEgress == nil {
			t.Fatal("missing authority callback")
		}
		checked = true
		if e := request.AuthorizeEgress(ctx); e != nil {
			return providers.VisionResponse{}, e
		}
		dispatched = true
		return providers.VisionResponse{Components: json.RawMessage(`{"caption":{"status":"ok","text":"should not publish"}}`)}, nil
	}
	_ = s.directWorkerRun(f.ctx, "egress-worker", created.Run.ID)
	if !checked || dispatched {
		t.Fatalf("callback checked=%v image dispatched=%v", checked, dispatched)
	}
	var count int
	if err = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.analysis_component_results WHERE run_id=$1::uuid`, created.Run.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("stale execution published")
	}
}

func TestDirectWorkerSingleConnectionRemainsAvailableDuringInference(t *testing.T) {
	f, s := directTestFixture(t, 1)
	created, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "single-connection", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, f.url, database.PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); pool.Close() }()
	repo, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("direct-test-key", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	ring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	settingsRepo, err := settings.NewRepository(pool, ring)
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := runtimeconfig.NewResolver(settingsRepo, "direct.integration.v1")
	if err != nil {
		t.Fatal(err)
	}
	s.repo = repo
	s.resolver = resolver
	s.shared = directTestInput{Service: &service{Repository: repo}, repo: repo}
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	s.generate = func(callCtx context.Context, _ runtimeconfig.Snapshot, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
		close(entered)
		select {
		case <-release:
		case <-callCtx.Done():
			return providers.VisionResponse{}, callCtx.Err()
		}
		if err := request.AuthorizeEgress(callCtx); err != nil {
			return providers.VisionResponse{}, err
		}
		return providers.VisionResponse{Components: json.RawMessage(`{"caption":{"status":"ok","text":"single connection works"}}`)}, nil
	}
	go func() { done <- s.RunWorker(ctx, "single-connection-worker") }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("worker stopped before generation: %v", err)
	case <-ctx.Done():
		t.Fatal("worker could not start with one connection")
	}
	apiCtx, apiCancel := context.WithTimeout(ctx, 2*time.Second)
	_, err = s.Get(apiCtx, f.human(), created.Run.ID)
	apiCancel()
	if err != nil {
		t.Fatalf("API blocked during generation: %v", err)
	}
	close(release)
	for {
		out, e := s.Get(ctx, f.human(), created.Run.ID)
		if e != nil {
			t.Fatal(e)
		}
		if out.Run.Counts.Succeeded == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker did not publish with one connection")
		case <-time.After(50 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

func TestDirectExpiredLeaseDoesNotRetryPaidInference(t *testing.T) {
	f, s := directTestFixture(t, 2)
	created, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "direct-no-retry", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := begin(f.ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	actor, err := directActor(f.ctx, tx, created.Run.ID)
	end(tx)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.shared.Claim(f.ctx, actor, ClaimInput{RunID: created.Run.ID, RequestKey: "before-crash", WorkerID: "worker-before-crash", Limit: 1})
	if err != nil || len(batch.Items) != 1 {
		t.Fatalf("initial claim: items=%d err=%v", len(batch.Items), err)
	}
	var maxAttempts int
	if err = f.pool.QueryRow(f.ctx, `SELECT j.max_attempts FROM carlina.jobs j JOIN carlina.analysis_batch_items bi ON bi.job_id=j.job_id WHERE bi.batch_id=$1::uuid`, batch.ID).Scan(&maxAttempts); err != nil || maxAttempts != 1 {
		t.Fatalf("direct max attempts=%d err=%v", maxAttempts, err)
	}
	if _, err = f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id IN(SELECT job_id FROM carlina.analysis_batch_items WHERE batch_id=$1::uuid)`, batch.ID); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.generate = func(ctx context.Context, _ runtimeconfig.Snapshot, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
		calls++
		if err := request.AuthorizeEgress(ctx); err != nil {
			return providers.VisionResponse{}, err
		}
		return providers.VisionResponse{Components: json.RawMessage(`{"caption":{"status":"ok","text":"other asset"}}`)}, nil
	}
	if err = s.directWorkerRun(f.ctx, "worker-after-crash", created.Run.ID); err != nil {
		t.Fatal(err)
	}
	var state string
	var attempts int
	if err = f.pool.QueryRow(f.ctx, `SELECT j.state,j.attempt_count FROM carlina.jobs j JOIN carlina.analysis_batch_items bi ON bi.job_id=j.job_id WHERE bi.batch_id=$1::uuid`, batch.ID).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != "dead" || attempts != 1 || calls != 1 {
		t.Fatalf("expired state=%s attempts=%d later calls=%d", state, attempts, calls)
	}
	if err = s.directWorkerRun(f.ctx, "worker-after-crash", created.Run.ID); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("expired item was dispatched again")
	}
	direct, err := s.Get(f.ctx, f.human(), created.Run.ID)
	if err != nil || direct.Run.Counts.Failed != 1 || direct.Run.Counts.Succeeded != 1 {
		t.Fatalf("recovery counts=%+v err=%v", direct.Run.Counts, err)
	}
	// A one-attempt run without a same-transaction direct binding must not commit.
	badInput, err := NormalizeRun(CreateRunInput{RequestKey: "invalid-passive-one-attempt", AssetIDs: f.assets, Model: "synthetic-v1", Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := CanonicalDigest(badInput)
	if err != nil {
		t.Fatal(err)
	}
	badTx, err := begin(f.ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	g, err := authorize(f.ctx, badTx, f.actor)
	if err != nil {
		end(badTx)
		t.Fatal(err)
	}
	_, err = f.repo.createRunTx(f.ctx, badTx, g, badInput, digest, 1)
	if err != nil {
		end(badTx)
		t.Fatalf("prepare one-attempt passive run: %v", err)
	}
	err = commit(f.ctx, badTx)
	end(badTx)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("one-attempt passive commit = %v", err)
	}
	passive := f.run(t, "passive-retry-budget", Caption)
	if err = f.pool.QueryRow(f.ctx, `SELECT min(j.max_attempts) FROM carlina.jobs j JOIN carlina.analysis_run_items i ON i.job_id=j.job_id WHERE i.run_id=$1::uuid`, passive.ID).Scan(&maxAttempts); err != nil || maxAttempts != 3 {
		t.Fatalf("passive max attempts=%d err=%v", maxAttempts, err)
	}
}

func TestDirectProviderOutageStopsRemainingWork(t *testing.T) {
	for _, code := range []string{"provider.rate_limited", "provider.remote_error"} {
		t.Run(code, func(t *testing.T) {
			f, s := directTestFixture(t, 2)
			created, err := s.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "provider-outage", AssetIDs: f.assets, ProviderKey: "direct-test-vertex", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.generate = func(ctx context.Context, _ runtimeconfig.Snapshot, _, _ string, request providers.VisionRequest) (providers.VisionResponse, error) {
				if err := request.AuthorizeEgress(ctx); err != nil {
					return providers.VisionResponse{}, err
				}
				calls++
				return providers.VisionResponse{}, &providers.ProviderError{Code: code}
			}
			if err = s.directWorkerRun(f.ctx, "provider-outage-worker", created.Run.ID); err != nil {
				t.Fatal(err)
			}
			run, err := s.Get(f.ctx, f.human(), created.Run.ID)
			if err != nil || calls != 1 || run.Run.State != "cancelled" || run.Run.Counts.Cancelled != 1 || run.LastErrorCode != "provider_unavailable" {
				t.Fatalf("outage: calls=%d state=%s counts=%+v code=%s err=%v", calls, run.Run.State, run.Run.Counts, run.LastErrorCode, err)
			}
			_ = s.directWorkerRun(f.ctx, "provider-outage-worker", created.Run.ID)
			if calls != 1 {
				t.Fatal("provider outage dispatched the remaining photo")
			}
		})
	}
}
