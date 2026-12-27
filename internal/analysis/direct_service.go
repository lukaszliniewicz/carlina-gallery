package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

var directModelPattern = regexp.MustCompile(`^gemini-[a-z0-9][a-z0-9.-]{0,110}$`)

type directService struct {
	repo          *Repository
	shared        Service
	resolver      DirectRuntimeResolver
	logger        *slog.Logger
	workerRunning atomic.Bool
	generate      func(context.Context, runtimeconfig.Snapshot, string, string, providers.VisionRequest) (providers.VisionResponse, error)
}

func NewDirectService(repo *Repository, shared Service, resolver DirectRuntimeResolver, logger *slog.Logger) (DirectService, error) {
	if repo == nil || shared == nil || resolver == nil || logger == nil {
		return nil, ErrInvalidInput
	}
	return &directService{repo: repo, shared: shared, resolver: resolver, logger: logger, generate: func(ctx context.Context, s runtimeconfig.Snapshot, key, digest string, request providers.VisionRequest) (providers.VisionResponse, error) {
		return s.Registry.GenerateVision(ctx, key, digest, request)
	}}, nil
}
func normalizeDirect(input DirectRunInput) (DirectRunInput, CreateRunInput, AccessSpec, error) {
	if input.ModelID == "" {
		input.ModelID = "gemini-3.8-flash"
	}
	input.ModelID = strings.TrimSpace(input.ModelID)
	if !directModelPattern.MatchString(input.ModelID) {
		return input, CreateRunInput{}, AccessSpec{}, ErrInvalidInput
	}
	if input.MediaResolution == "" {
		input.MediaResolution = "high"
	}
	if input.MediaResolution != "low" && input.MediaResolution != "medium" && input.MediaResolution != "high" {
		return input, CreateRunInput{}, AccessSpec{}, ErrInvalidInput
	}
	if input.MaxOutputTokens == 0 {
		input.MaxOutputTokens = 4096
	}
	if input.MaxOutputTokens < 256 || input.MaxOutputTokens > 8192 || !ValidKey(input.ProviderKey) || (input.Recipe != "catalogue" && input.Recipe != "screen") {
		return input, CreateRunInput{}, AccessSpec{}, ErrInvalidInput
	}
	run, err := NormalizeRun(CreateRunInput{RequestKey: input.RequestKey, AssetIDs: input.AssetIDs, Model: input.ModelID, Instructions: input.Instructions, Components: input.Components, BatchSize: 1, MaxInFlight: 1, LeaseSeconds: 300})
	if err != nil {
		return input, run, AccessSpec{}, err
	}
	spec, err := NormalizeAccess(AccessSpec{LibraryID: input.LibraryID, Destination: "Vertex AI", ApproveExternal: input.ApproveExternal, AllowManaged: input.AllowManaged, SourceBindingIDs: input.SourceBindingIDs, Recipe: input.Recipe, ExpiresInSeconds: 604800})
	if err != nil {
		return input, run, spec, err
	}
	input.Components = run.Components
	input.AssetIDs = run.AssetIDs
	input.Instructions = run.Instructions
	input.SourceBindingIDs = spec.SourceBindingIDs
	return input, run, spec, nil
}

func (s *directService) Create(ctx context.Context, actor HumanActor, input DirectRunInput) (DirectRun, error) {
	input, run, spec, err := normalizeDirect(input)
	if err != nil {
		return DirectRun{}, err
	}
	snap, err := s.resolver.Resolve(ctx)
	if err != nil || snap.Registry == nil {
		return DirectRun{}, ErrConflict
	}
	var providerDigest string
	for _, p := range snap.Registry.VisionProviders() {
		if p.Key == input.ProviderKey {
			providerDigest = p.ConfigDigest
			break
		}
	}
	if !ValidDigest(providerDigest) {
		return DirectRun{}, ErrInvalidInput
	}
	digest, err := CanonicalDigest(input)
	if err != nil {
		return DirectRun{}, err
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return DirectRun{}, err
	}
	defer end(tx)
	if _, err = tx.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
		return DirectRun{}, safeDB(err)
	}
	err = require(ctx, tx, `SELECT TRUE FROM carlina.installation i JOIN carlina.runtime_configuration_activations a ON a.activation_generation=i.runtime_configuration_activation_generation AND a.revision_id=i.runtime_configuration_revision_id AND a.revision_digest=i.runtime_configuration_digest AND a.definition_set_digest=i.runtime_configuration_definition_set_digest AND a.validation_status='ok' JOIN carlina.runtime_configuration_validations v ON v.validation_id=a.validation_id AND v.revision_id=a.revision_id AND v.revision_digest=a.revision_digest AND v.secret_material_set_digest=a.secret_material_set_digest AND v.definition_set_digest=a.definition_set_digest AND v.status='ok' JOIN carlina.embedding_provider_profiles p ON p.provider_key=$6 AND p.kind='vertex' AND p.config_digest=$7 AND p.state<>'disabled' WHERE i.singleton AND i.runtime_configuration_activation_generation=$1 AND i.runtime_configuration_revision_id=$2::uuid AND i.runtime_configuration_digest=$3 AND i.runtime_configuration_definition_set_digest=$4 AND v.adapter_build=$5 FOR SHARE OF p`, snap.ActivationGeneration, snap.RevisionID, snap.RuntimeDigest, snap.DefinitionSetDigest, snap.AdapterBuild, input.ProviderKey, providerDigest)
	if err != nil {
		return DirectRun{}, err
	}
	if err = lockDirectHuman(ctx, tx, actor, input.LibraryID, true); err != nil {
		return DirectRun{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('carlina-direct-analysis:'||$1||':'||$2||':'||$3,0))`, input.LibraryID, actor.UserID, input.RequestKey); err != nil {
		return DirectRun{}, safeDB(err)
	}
	var prior, old string
	err = tx.QueryRow(ctx, `SELECT run_id::text,request_digest FROM carlina.analysis_direct_bindings WHERE library_id=$1::uuid AND user_id=$2::uuid AND request_key=$3`, input.LibraryID, actor.UserID, input.RequestKey).Scan(&prior, &old)
	if err == nil {
		if old != digest {
			return DirectRun{}, ErrConflict
		}
		out, e := directLoad(ctx, tx, prior)
		if e != nil {
			return out, e
		}
		if e = commit(ctx, tx); e != nil {
			return DirectRun{}, e
		}
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return DirectRun{}, safeDB(err)
	}
	token, hash, err := NewToken()
	if err != nil {
		return DirectRun{}, err
	}
	_, err = issueAccessTx(ctx, tx, actor.UserID, spec, token, hash)
	if err != nil {
		return DirectRun{}, err
	}
	g, err := authorize(ctx, tx, Actor{TokenHash: hash})
	if err != nil {
		return DirectRun{}, err
	}
	rd, err := CanonicalDigest(run)
	if err != nil {
		return DirectRun{}, err
	}
	created, err := s.repo.createRunTx(ctx, tx, g, run, rd, 1)
	if err != nil {
		return DirectRun{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.analysis_direct_bindings(run_id,library_id,user_id,request_key,request_digest,revision_id,activation_generation,runtime_digest,definition_set_digest,adapter_build,provider_key,provider_digest,model_id,media_resolution,max_output_tokens) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6::uuid,$7,$8,$9,$10,$11,$12,$13,$14,$15)`, created.ID, input.LibraryID, actor.UserID, input.RequestKey, digest, snap.RevisionID, snap.ActivationGeneration, snap.RuntimeDigest, snap.DefinitionSetDigest, snap.AdapterBuild, input.ProviderKey, providerDigest, input.ModelID, input.MediaResolution, input.MaxOutputTokens)
	if err != nil {
		return DirectRun{}, safeDB(err)
	}
	out, err := directLoad(ctx, tx, created.ID)
	if err != nil {
		return out, err
	}
	if err = commit(ctx, tx); err != nil {
		return DirectRun{}, err
	}
	return out, nil
}

func (s *directService) Options(ctx context.Context, actor HumanActor, library string) (DirectOptions, error) {
	out := DirectOptions{LibraryID: library, DefaultModel: "gemini-3.8-flash", MaxRunItems: MaxRunItems, Providers: []DirectProvider{}, Sources: []DirectSource{}}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return out, err
	}
	defer end(tx)
	if err = lockDirectHuman(ctx, tx, actor, library, true); err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, `SELECT source_binding_id::text,kind FROM carlina.source_bindings WHERE library_id=$1::uuid AND state='active' ORDER BY source_binding_id`, library)
	if err != nil {
		return out, safeDB(err)
	}
	var sources []DirectSource
	for rows.Next() {
		var v DirectSource
		if err = rows.Scan(&v.ID, &v.Kind); err != nil {
			rows.Close()
			return out, safeDB(err)
		}
		sources = append(sources, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, safeDB(err)
	}
	for _, v := range sources {
		if _, err = readSource(ctx, tx, actor.UserID, library, v.ID); err != nil {
			if errors.Is(err, ErrAccessDenied) {
				continue
			}
			return out, err
		}
		if v.Kind == "nextcloud_dav" {
			v.DisplayName = "Nextcloud"
		} else {
			v.DisplayName = "Local source"
		}
		out.Sources = append(out.Sources, v)
	}
	if err = commit(ctx, tx); err != nil {
		return out, err
	}
	snap, err := s.resolver.Resolve(ctx)
	if errors.Is(err, settings.ErrInactive) {
		return out, nil
	}
	if err != nil || snap.Registry == nil {
		return out, ErrConflict
	}
	for _, p := range snap.Registry.VisionProviders() {
		out.Providers = append(out.Providers, DirectProvider{Key: p.Key, DisplayName: p.DisplayName})
	}
	return out, nil
}
func (s *directService) Get(ctx context.Context, actor HumanActor, id string) (DirectRun, error) {
	if !ValidUUID(id) {
		return DirectRun{}, ErrInvalidInput
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return DirectRun{}, err
	}
	defer end(tx)
	var library string
	err = tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.analysis_direct_bindings WHERE run_id=$1::uuid`, id).Scan(&library)
	if err != nil {
		return DirectRun{}, safeDB(err)
	}
	if err = lockDirectHuman(ctx, tx, actor, library, false); err != nil {
		return DirectRun{}, err
	}
	out, err := directLoad(ctx, tx, id)
	if err != nil {
		return out, err
	}
	if err = commit(ctx, tx); err != nil {
		return DirectRun{}, err
	}
	return out, nil
}
func (s *directService) List(ctx context.Context, actor HumanActor, input DirectListInput) (DirectRunPage, error) {
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 20 {
		return DirectRunPage{}, ErrInvalidInput
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return DirectRunPage{}, err
	}
	defer end(tx)
	if err = lockDirectHuman(ctx, tx, actor, input.LibraryID, false); err != nil {
		return DirectRunPage{}, err
	}
	rows, err := tx.Query(ctx, `SELECT b.run_id::text FROM carlina.analysis_direct_bindings b JOIN carlina.analysis_runs r ON r.run_id=b.run_id WHERE b.library_id=$1::uuid ORDER BY r.created_at DESC,r.run_id DESC LIMIT $2`, input.LibraryID, input.Limit)
	if err != nil {
		return DirectRunPage{}, safeDB(err)
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return DirectRunPage{}, safeDB(err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return DirectRunPage{}, safeDB(err)
	}
	out := DirectRunPage{Items: []DirectRun{}}
	for _, id := range ids {
		v, e := directLoad(ctx, tx, id)
		if e != nil {
			return out, e
		}
		out.Items = append(out.Items, v)
	}
	if err = commit(ctx, tx); err != nil {
		return DirectRunPage{}, err
	}
	return out, nil
}
func (s *directService) Cancel(ctx context.Context, actor HumanActor, input RunCommand) (DirectRun, error) {
	if !ValidUUID(input.RunID) {
		return DirectRun{}, ErrInvalidInput
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return DirectRun{}, err
	}
	defer end(tx)
	var library string
	err = tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.analysis_direct_bindings WHERE run_id=$1::uuid`, input.RunID).Scan(&library)
	if err != nil {
		return DirectRun{}, safeDB(err)
	}
	if err = lockDirectHuman(ctx, tx, actor, library, true); err != nil {
		return DirectRun{}, err
	}
	if err = s.repo.cancelWithJobs(ctx, tx, input.RunID); err != nil {
		return DirectRun{}, err
	}
	out, err := directLoad(ctx, tx, input.RunID)
	if err != nil {
		return out, err
	}
	if err = commit(ctx, tx); err != nil {
		return DirectRun{}, err
	}
	return out, nil
}

func (s *directService) Results(ctx context.Context, actor HumanActor, input ResultsInput) (ResultPage, error) {
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 20 {
		return ResultPage{}, ErrInvalidInput
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return ResultPage{}, err
	}
	defer end(tx)
	items, c, key, err := directPage(ctx, tx, actor, input.RunID, input.Cursor, "", "results")
	if err != nil {
		return ResultPage{}, err
	}
	out := ResultPage{Items: []AssetResult{}}
	for _, item := range items {
		if item.Ordinal <= c.After {
			continue
		}
		if len(out.Items) == input.Limit {
			out.NextCursor = encodeCursor(key, c)
			break
		}
		out.Items = append(out.Items, item.Result)
		c.After = item.Ordinal
	}
	if err = commit(ctx, tx); err != nil {
		return ResultPage{}, err
	}
	return out, nil
}
func (s *directService) Search(ctx context.Context, actor HumanActor, input SearchInput) (SearchPage, error) {
	input.Query = strings.TrimSpace(input.Query)
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 20 || input.Query == "" || !utf8.ValidString(input.Query) || len(input.Query) > 1024 || utf8.RuneCountInString(input.Query) > 256 || strings.ContainsRune(input.Query, 0) {
		return SearchPage{}, ErrInvalidInput
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return SearchPage{}, err
	}
	defer end(tx)
	items, c, key, err := directPage(ctx, tx, actor, input.RunID, input.Cursor, input.Query, "search")
	if err != nil {
		return SearchPage{}, err
	}
	rows, err := tx.Query(ctx, `WITH docs AS (SELECT ordinal,text FROM jsonb_to_recordset($1::jsonb) AS doc(ordinal integer,text text)),q AS (SELECT plainto_tsquery('simple',$2) query) SELECT docs.ordinal,ts_headline('simple',docs.text,q.query,'StartSel=, StopSel=, MaxWords=35, MinWords=10, MaxFragments=1') FROM docs CROSS JOIN q WHERE docs.ordinal>$3 AND to_tsvector('simple',docs.text)@@q.query ORDER BY docs.ordinal LIMIT $4`, jsonBytes(items), input.Query, c.After, input.Limit+1)
	if err != nil {
		return SearchPage{}, safeDB(err)
	}
	byOrdinal := map[int]AssetResult{}
	for _, i := range items {
		byOrdinal[i.Ordinal] = i.Result
	}
	out := SearchPage{Hits: []SearchHit{}}
	for rows.Next() {
		var ordinal int
		var snippet string
		if err = rows.Scan(&ordinal, &snippet); err != nil {
			rows.Close()
			return SearchPage{}, safeDB(err)
		}
		if len(out.Hits) == input.Limit {
			out.NextCursor = encodeCursor(key, c)
			continue
		}
		v := byOrdinal[ordinal]
		out.Hits = append(out.Hits, SearchHit{ItemID: v.ItemID, AssetID: v.AssetID, RevisionID: v.RevisionID, Snippet: snippet})
		c.After = ordinal
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return SearchPage{}, safeDB(err)
	}
	if err = commit(ctx, tx); err != nil {
		return SearchPage{}, err
	}
	return out, nil
}

// directVisionInstructions includes the frozen taxonomy definitions supplied to
// the validator. It never adds current source or asset metadata.
func directVisionInstructions(manifest Manifest) (string, error) {
	if !utf8.ValidString(manifest.Instructions) {
		return "", ErrInvalidInput
	}
	for _, node := range manifest.Nodes {
		if !utf8.ValidString(node.ID) || !utf8.ValidString(node.Key) || !utf8.ValidString(node.Label) || !utf8.ValidString(node.Definition) || !utf8.ValidString(node.Facet) {
			return "", ErrInvalidInput
		}
		for _, ancestor := range node.Ancestors {
			if !utf8.ValidString(ancestor) {
				return "", ErrInvalidInput
			}
		}
	}
	nodes, err := json.Marshal(manifest.Nodes)
	if err != nil {
		return "", ErrInvalidInput
	}
	instructions := manifest.Instructions + "\nReturn only the JSON object matching the supplied response schema.\nAllowed taxonomy nodes (IDs, labels, definitions):\n" + string(nodes)
	if len(instructions) > 65536 {
		return "", ErrLimit
	}
	return instructions, nil
}

// directComponents keeps the shared strict envelope rules and never exposes
// partially accepted content from an invalid envelope.
func directComponents(raw json.RawMessage, requested []Component, useResponse bool) (map[Component]json.RawMessage, bool) {
	var components map[Component]json.RawMessage
	valid := useResponse && DecodeStrict(raw, &components) == nil && components != nil
	if valid {
		allowed := make(map[Component]bool, len(requested))
		for _, component := range requested {
			allowed[component] = true
		}
		for component := range components {
			if !allowed[component] {
				valid = false
				break
			}
		}
	}
	if valid {
		return components, true
	}
	failed := make(map[Component]json.RawMessage, len(requested))
	for _, component := range requested {
		failed[component] = json.RawMessage(`{"status":"failed"}`)
	}
	return failed, false
}

// logProviderFailure never includes raw errors or provider-supplied text.
func (s *directService) logProviderFailure(ctx context.Context, err error) {
	if s.logger == nil || err == nil {
		return
	}
	code, status := "provider_error", 0
	var p *providers.ProviderError
	if errors.As(err, &p) {
		switch p.Code {
		case "provider.request_invalid", "provider.response_invalid", "provider.response_oversized", "provider.timeout", "provider.unavailable", "provider.redirect_refused", "provider.request_rejected", "provider.authentication", "provider.rate_limited", "provider.remote_error", "provider.not_configured", "provider.config_invalid", "provider.config_mismatch", "vision.blocked", "vision.output_truncated", "vision.request_invalid", "vision.response_invalid":
			code = p.Code
		}
		if p.HTTPStatus >= 100 && p.HTTPStatus <= 599 {
			status = p.HTTPStatus
		}
	}
	attributes := []any{"provider_code", code, "http_status", status}
	if p != nil {
		googleStatus, hints := p.RejectionHints()
		if googleStatus != "" {
			attributes = append(attributes, "google_status", googleStatus)
		}
		if len(hints) != 0 {
			attributes = append(attributes, "parameter_hints", hints)
		}
	}
	s.logger.WarnContext(ctx, "visual analysis provider call failed", attributes...)
}

func directOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	var p *providers.ProviderError
	if errors.As(err, &p) {
		switch p.Code {
		case "provider.authentication":
			return "provider_auth"
		case "provider.not_configured", "provider.config_invalid", "provider.config_mismatch", "provider.unavailable",
			"provider.remote_error", "provider.rate_limited", "provider.timeout", "provider.request_rejected", "provider.redirect_refused":
			return "provider_unavailable"
		case "vision.output_truncated":
			return "output_truncated"
		case "vision.blocked":
			return "blocked"
		case "vision.response_invalid", "provider.response_invalid", "provider.response_oversized":
			return "response_invalid"
		}
	}
	return "provider_error"
}
func (s *directService) RunWorker(ctx context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" || len(workerID) > 200 {
		return ErrInvalidInput
	}
	if !s.workerRunning.CompareAndSwap(false, true) {
		return ErrConflict
	}
	defer s.workerRunning.Store(false)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.directWorkerStep(ctx, workerID); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func (s *directService) directWorkerStep(ctx context.Context, workerID string) error {
	rows, err := s.repo.pool.Query(ctx, `SELECT b.run_id::text FROM carlina.analysis_direct_bindings b JOIN carlina.analysis_run_states st ON st.run_id=b.run_id WHERE st.cancelled_at IS NULL AND EXISTS(SELECT 1 FROM carlina.analysis_run_items i JOIN carlina.jobs j ON j.job_id=i.job_id WHERE i.run_id=b.run_id AND j.state IN ('queued','waiting','running')) ORDER BY b.run_id LIMIT 16`)
	if err != nil {
		return safeDB(err)
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return safeDB(err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return safeDB(err)
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err = s.directWorkerRun(ctx, workerID, id); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}
func (s *directService) directWorkerRun(ctx context.Context, workerID, id string) error {
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return err
	}
	actor, err := directActor(ctx, tx, id)
	if err != nil {
		end(tx)
		return err
	}
	var provider, digest, model, resolution string
	var maxTokens int
	var revision, runtimeDigest, definitionDigest, adapterBuild string
	var generation int64
	err = tx.QueryRow(ctx, `SELECT provider_key,provider_digest,model_id,media_resolution,max_output_tokens,revision_id::text,activation_generation,runtime_digest,definition_set_digest,adapter_build FROM carlina.analysis_direct_bindings WHERE run_id=$1::uuid`, id).Scan(&provider, &digest, &model, &resolution, &maxTokens, &revision, &generation, &runtimeDigest, &definitionDigest, &adapterBuild)
	end(tx)
	if err != nil {
		return safeDB(err)
	}
	key, _, err := NewToken()
	if err != nil {
		return err
	}
	batch, err := s.shared.Claim(ctx, actor, ClaimInput{RunID: id, RequestKey: key, WorkerID: workerID, Limit: 1})
	if err != nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return err
	}
	if len(batch.Items) == 0 {
		return nil
	}
	item := batch.Items[0]
	snap, err := s.resolver.Resolve(ctx)
	if err != nil || snap.Registry == nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return ErrConflict
	}
	if snap.RevisionID != revision || snap.ActivationGeneration != generation || snap.RuntimeDigest != runtimeDigest || snap.DefinitionSetDigest != definitionDigest || snap.AdapterBuild != adapterBuild {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return ErrConflict
	}
	matched := false
	for _, p := range snap.Registry.VisionProviders() {
		if p.Key == provider && p.ConfigDigest == digest {
			matched = true
			break
		}
	}
	if !matched {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return ErrConflict
	}
	tx, err = begin(ctx, s.repo)
	if err != nil {
		return err
	}
	err = lockDirectRuntime(ctx, tx, actor)
	end(tx)
	if err != nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return err
	}
	if batch.Manifest == nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return ErrConflict
	}
	instructions, err := directVisionInstructions(*batch.Manifest)
	if err != nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return err
	}
	inputRequest := InputRequest{RunID: id, BatchID: batch.ID, ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256}
	image, err := s.shared.Input(ctx, actor, inputRequest)
	if err != nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	started := time.Now()
	response, callErr := s.generate(callCtx, snap, provider, digest, providers.VisionRequest{ModelID: model, MediaResolution: resolution, MaxOutputTokens: maxTokens, MediaType: "image/jpeg", Image: image.Data, ResponseSchema: batch.Manifest.ResultSchema, Instructions: instructions, AuthorizeEgress: func(checkCtx context.Context) error {
		_, e := s.repo.AuthorizeInput(checkCtx, actor, inputRequest)
		return e
	}})
	cancel()
	if callErr != nil {
		s.logProviderFailure(ctx, callErr)
	}
	elapsed := time.Since(started).Milliseconds()
	outcome := directOutcome(callErr)
	components, valid := directComponents(response.Components, batch.Manifest.Components, callErr == nil)
	if callErr == nil && !valid {
		outcome = "response_invalid"
	}
	observationCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	obsErr := s.repo.directObservation(observationCtx, id, batch, item, elapsed, response, outcome)
	done()
	if obsErr != nil {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return obsErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	key, _, err = NewToken()
	if err != nil {
		return err
	}
	_, err = s.shared.Submit(ctx, actor, SubmitInput{RunID: id, BatchID: batch.ID, BatchToken: batch.Token, RequestKey: key, Items: []ItemSubmission{{ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256, Components: components}}})
	if err != nil || outcome == "provider_auth" || outcome == "provider_unavailable" {
		if ctx.Err() == nil {
			_ = s.repo.directCancel(ctx, id)
		}
		return err
	}
	return nil
}

// Manifest returns the frozen definitions to a currently authorized member.
func (s *directService) Manifest(ctx context.Context, actor HumanActor, id string) (Manifest, error) {
	if !ValidUUID(id) {
		return Manifest{}, ErrInvalidInput
	}
	tx, err := begin(ctx, s.repo)
	if err != nil {
		return Manifest{}, err
	}
	defer end(tx)
	var g grant
	err = tx.QueryRow(ctx, `SELECT b.library_id::text,r.access_id::text,g.destination,g.recipe FROM carlina.analysis_direct_bindings b JOIN carlina.analysis_runs r ON r.run_id=b.run_id JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id WHERE b.run_id=$1::uuid`, id).Scan(&g.LibraryID, &g.AccessID, &g.Destination, &g.Recipe)
	if err != nil {
		return Manifest{}, safeDB(err)
	}
	if err = lockDirectHuman(ctx, tx, actor, g.LibraryID, false); err != nil {
		return Manifest{}, err
	}
	run, err := loadRun(ctx, tx, g, id)
	if err != nil {
		return Manifest{}, err
	}
	if err = commit(ctx, tx); err != nil {
		return Manifest{}, err
	}
	return run.Manifest, nil
}
