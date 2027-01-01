//go:build integration

package aisettings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type gallery struct {
	ctx    context.Context
	pool   *pgxpool.Pool
	server *Service // the process that an administrator talks to
	worker *Service // another process with the same database and key
	admin  settings.Actor
}

func openGallery(t *testing.T) gallery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := identity.NewCredentialCipher(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	searchRepository, err := search.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	own := searchmodel.New(t.TempDir(), 1)
	g := gallery{ctx: ctx, pool: pool, server: New(pool, cipher, searchRepository, own), worker: New(pool, cipher, searchRepository, own)}
	g.admin.RequestID = "ai-settings-test"
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ('ai-settings', 'AI settings', 'active', 'admin') RETURNING user_id::text`).Scan(&g.admin.UserID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, client_label, idle_expires_at, absolute_expires_at)
		SELECT user_id, repeat('a', 64), repeat('b', 64), auth_revision, 'ai-settings',
			clock_timestamp() + interval '1 hour', clock_timestamp() + interval '1 hour'
		FROM carlina.users WHERE user_id = $1::uuid RETURNING session_id::text`, g.admin.UserID).Scan(&g.admin.SessionID); err != nil {
		t.Fatal(err)
	}
	return g
}

// connect connects the model of a server from its address, name and key alone.
func (g gallery) connect(t *testing.T, server *testsupport.EmbeddingServer, model, key string) Provider {
	t.Helper()
	provider, err := g.server.Connect(g.ctx, g.admin, NewProvider{
		Kind: search.ProviderOpenAIMultimodal, Endpoint: server.URL, Credential: Secret(key), Model: &NewModel{ID: model},
	})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

// space returns the space of a provider as the database has it now.
func (g gallery) space(t *testing.T, provider Provider) search.Space {
	t.Helper()
	spaces, err := g.server.search.ListSpaces(g.ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(spaces, func(space search.Space) bool { return space.ProviderKey == provider.Key })
	if index < 0 {
		t.Fatalf("provider %s has no space", provider.Key)
	}
	return spaces[index]
}

func (g gallery) providers(t *testing.T) []Provider {
	t.Helper()
	connected, err := g.server.Providers(g.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return connected
}

func problemOf(err error) Problem {
	var failed *TestError
	if errors.As(err, &failed) {
		return failed.Problem
	}
	return ""
}

func TestAModelIsConnectedFromItsAddressAndNameAndUsedAtOnce(t *testing.T) {
	g := openGallery(t)
	if connected := g.providers(t); len(connected) != 0 {
		t.Fatalf("a new gallery has providers: %+v", connected)
	}
	if registry, err := g.worker.Registry(g.ctx); err != nil || registry == nil {
		t.Fatalf("a gallery without providers: %v, %v", registry, err)
	}

	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "Pictures/Model-1", Key: "secret-key"})
	provider := g.connect(t, server, "Pictures/Model-1", "secret-key")
	if provider.Name != "Pictures/Model-1" || provider.Endpoint != server.URL || !provider.HasCredential ||
		provider.TimeoutSeconds != 60 || provider.CanDescribe || len(provider.Models) != 1 {
		t.Fatalf("connected provider = %+v", provider)
	}
	if model := provider.Models[0]; model.State != StateReady || model.Problem != "" || model.Model != "Pictures/Model-1" ||
		model.Dimension != 128 || model.SpaceID == "" {
		t.Fatalf("connected model = %+v, want it ready without another check", model)
	}
	for name, process := range map[string]*Service{"server": g.server, "worker": g.worker} {
		if vector, err := process.EmbedText(g.ctx, g.space(t, provider), "a lighthouse"); err != nil || len(vector) != 128 {
			t.Errorf("%s: %d numbers, %v", name, len(vector), err)
		}
	}

	var saved, audit string
	if err := g.pool.QueryRow(g.ctx, `SELECT value::text FROM carlina.settings WHERE topic = 'ai'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if err := g.pool.QueryRow(g.ctx, `SELECT string_agg(details::text, '') FROM carlina.audit_events`).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved+audit, "secret-key") || strings.Contains(audit, server.URL) {
		t.Fatalf("a key or an address is where it must not be: %s %s", saved, audit)
	}

	if _, err := g.server.Connect(g.ctx, g.admin, NewProvider{
		Kind: search.ProviderOpenAIMultimodal, Endpoint: server.URL, Credential: "secret-key", Model: &NewModel{ID: "Pictures/Model-1"},
	}); !errors.Is(err, ErrAlreadyConnected) {
		t.Fatalf("the same model again: %v", err)
	}
}

// Whoever compares what they have asked with what is connected now has to find the same.
func TestEverybodyGetsTheSameProviders(t *testing.T) {
	g := openGallery(t)
	testsupport.Exec(t, g.pool, `INSERT INTO carlina.settings (topic, value) VALUES ($1, '{"providers": []}')`, topic)
	const readers = 8
	found := make(chan *providers.Registry, readers)
	for range readers {
		go func() {
			registry, err := g.server.Registry(g.ctx)
			if err != nil {
				t.Error(err)
			}
			found <- registry
		}()
	}
	first := <-found
	for range readers - 1 {
		if <-found != first {
			t.Error("two of them have got other providers of the same version")
		}
	}
}

func TestAProviderThatFailsItsTestIsNotSaved(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{})
	for name, test := range map[string]struct {
		model  testsupport.EmbeddingModel
		change func(*NewProvider)
		want   Problem
	}{
		"wrong key":           {testsupport.EmbeddingModel{Name: "model", Key: "right"}, nil, ProblemRejectedKey},
		"unusable key":        {testsupport.EmbeddingModel{Name: "model"}, func(p *NewProvider) { p.Credential = "two\nlines" }, ProblemRejectedKey},
		"blind model":         {testsupport.EmbeddingModel{Name: "model", Blind: true}, nil, ProblemNoImages},
		"a server in trouble": {testsupport.EmbeddingModel{Name: "model", Status: http.StatusBadGateway}, nil, ProblemFailed},
		"nothing there":       {testsupport.EmbeddingModel{}, func(p *NewProvider) { p.Endpoint = "http://127.0.0.1:1" }, ProblemUnreachable},
		"public plain HTTP":   {testsupport.EmbeddingModel{}, func(p *NewProvider) { p.Endpoint = "HTTP://203.0.113.10" }, ProblemInsecureAddress},
	} {
		server.Load(test.model)
		input := NewProvider{
			Kind: search.ProviderOpenAIMultimodal, Endpoint: server.URL, Credential: "wrong", Model: &NewModel{ID: "model"},
		}
		if test.change != nil {
			test.change(&input)
		}
		if _, err := g.server.Connect(g.ctx, g.admin, input); problemOf(err) != test.want {
			t.Errorf("%s: %v, want %s", name, err, test.want)
		} else if strings.Contains(err.Error(), "private") {
			t.Errorf("%s: the error repeats the answer: %v", name, err)
		}
	}

	server.Load(testsupport.EmbeddingModel{Name: "the-real-name"})
	_, err := g.server.Connect(g.ctx, g.admin, NewProvider{
		Kind: search.ProviderOpenAIMultimodal, Endpoint: server.URL, Model: &NewModel{ID: "model"},
	})
	var failed *TestError
	if !errors.As(err, &failed) || failed.Problem != ProblemModelNotFound || !slices.Equal(failed.Models, []string{"the-real-name"}) {
		t.Fatalf("a model with another name: %+v", err)
	}
	for name, input := range map[string]NewProvider{
		"no kind":              {Endpoint: server.URL, Model: &NewModel{ID: "model"}},
		"no model":             {Kind: search.ProviderLlamaCPP, Endpoint: server.URL},
		"a model for Google":   {Kind: search.ProviderVertex, Credential: "{}", Model: &NewModel{ID: "model"}},
		"an address with path": {Kind: search.ProviderLlamaCPP, Endpoint: server.URL + "/v1", Model: &NewModel{ID: "model"}},
		"an address for Google": {
			Kind: search.ProviderVertex, Credential: "{}", Endpoint: server.URL,
		},
		"a wait of an hour": {Kind: search.ProviderLlamaCPP, Endpoint: server.URL, TimeoutSeconds: 3600, Model: &NewModel{ID: "model"}},
	} {
		if _, err := g.server.Connect(g.ctx, g.admin, input); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if connected := g.providers(t); len(connected) != 0 {
		t.Fatalf("a failed test left %+v", connected)
	}
}

func TestAKeptKeyNeverReachesAnotherAddress(t *testing.T) {
	g := openGallery(t)
	first := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model", Key: "secret-key"})
	second := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model", Key: "secret-key"})
	provider := g.connect(t, first, "model", "secret-key")

	_, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "Elsewhere", Endpoint: second.URL, TimeoutSeconds: 60})
	if !errors.Is(err, ErrCredentialRequired) || second.Requests() != 0 {
		t.Fatalf("another address without the key: %v after %d requests", err, second.Requests())
	}

	// Somebody who can write to the database cannot redirect the key either.
	if _, err := g.pool.Exec(g.ctx, `
		UPDATE carlina.settings
		SET value = jsonb_set(value, '{providers,0,endpoint}', to_jsonb($1::text)), version = version + 1
		WHERE topic = 'ai'`, second.URL); err != nil {
		t.Fatal(err)
	}
	altered := g.providers(t)[0]
	if altered.HasCredential || altered.Models[0].State != StateUnavailable || altered.Models[0].Problem != ProblemCredentialRequired {
		t.Fatalf("a provider with an altered address: %+v", altered)
	}
	if _, err := g.worker.EmbedText(g.ctx, g.space(t, provider), "a lighthouse"); !errors.Is(err, providers.ErrProviderNotConfigured) {
		t.Fatalf("work with an altered address: %v", err)
	}
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Models[0].Problem != ProblemCredentialRequired {
		t.Fatalf("a check with an altered address: %+v, %v", checked, err)
	}
	if second.Requests() != 0 {
		t.Fatalf("%d requests reached the other address", second.Requests())
	}

	changed, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{
		Name: "Elsewhere", Endpoint: second.URL, TimeoutSeconds: 90, Credential: "secret-key",
	})
	if err != nil || changed.Endpoint != second.URL || changed.Name != "Elsewhere" || changed.TimeoutSeconds != 90 ||
		!changed.HasCredential || changed.Models[0].State != StateReady {
		t.Fatalf("another address with the key: %+v, %v", changed, err)
	}
	if changed.Models[0].SpaceID != provider.Models[0].SpaceID {
		t.Fatal("another address for the same model started a new space")
	}
}

func TestAChangeReachesOnlyTheWorkOfItsProvider(t *testing.T) {
	g := openGallery(t)
	first := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "first", Key: "old"})
	second := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "second"})
	provider := g.connect(t, first, "first", "old")
	before := g.space(t, provider)

	other := g.connect(t, second, "second", "")
	if _, err := g.worker.EmbedText(g.ctx, before, "a lighthouse"); err != nil {
		t.Fatalf("work after another provider was connected: %v", err)
	}
	if _, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{
		Name: "Renamed", Endpoint: first.URL, TimeoutSeconds: 30,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.worker.EmbedText(g.ctx, before, "a lighthouse"); err != nil {
		t.Fatalf("work after another name and time limit: %v", err)
	}

	otherSpace := g.space(t, other)
	first.Load(testsupport.EmbeddingModel{Name: "first", Key: "new"})
	if _, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{
		Name: "Renamed", Endpoint: first.URL, TimeoutSeconds: 30, Credential: "new",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.worker.EmbedText(g.ctx, before, "a lighthouse"); !errors.Is(err, providers.ErrProviderConfigMismatch) {
		t.Fatalf("work that began with the former key: %v", err)
	}
	if _, err := g.worker.EmbedText(g.ctx, otherSpace, "a lighthouse"); err != nil {
		t.Fatalf("work of the other provider: %v", err)
	}
	if after := g.space(t, provider); after.ID != before.ID || after.DefinitionDigest != before.DefinitionDigest {
		t.Fatal("another key started a new space")
	}
}

func TestAProviderWithoutItsKeyLeavesTheOthersAlone(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	provider := g.connect(t, server, "model", "")
	google, _ := providers.Builtin(search.ProviderVertex)
	if err := g.server.records.Change(g.ctx, g.admin, topic, func(_ context.Context, _ pgx.Tx, value []byte) (any, error) {
		var saved record
		err := json.Unmarshal(value, &saved)
		saved.Providers = append(saved.Providers, google)
		return saved, err
	}); err != nil {
		t.Fatal(err)
	}
	connected := g.providers(t)
	if len(connected) != 2 || connected[1].HasCredential || !connected[1].CanDescribe ||
		connected[1].Models[0].State != StateUnavailable || connected[1].Models[0].Problem != ProblemCredentialRequired {
		t.Fatalf("providers = %+v", connected)
	}
	if connected[0].Models[0].State != StateReady {
		t.Fatalf("the other provider = %+v", connected[0])
	}
	if _, err := g.worker.EmbedText(g.ctx, g.space(t, provider), "a lighthouse"); err != nil {
		t.Fatalf("work of the other provider: %v", err)
	}
	if err := g.server.Remove(g.ctx, g.admin, google.Key); err != nil {
		t.Fatalf("removing the provider without a key: %v", err)
	}

	// An address that the gallery would not have saved is not used either.
	if _, err := g.pool.Exec(g.ctx, `
		UPDATE carlina.settings
		SET value = jsonb_set(value, '{providers,0,endpoint}', '"ftp://models.example.com"'), version = version + 1
		WHERE topic = 'ai'`); err != nil {
		t.Fatal(err)
	}
	if connected := g.providers(t); connected[0].Models[0].State != StateUnavailable || connected[0].Models[0].Problem != ProblemFailed {
		t.Fatalf("a provider with an unusable address = %+v", connected[0])
	}
	if _, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "model", Endpoint: server.URL, TimeoutSeconds: 60}); err != nil {
		t.Fatalf("correcting the address: %v", err)
	}
}

func TestATypedKeyStaysOutOfLogs(t *testing.T) {
	input := NewProvider{Kind: search.ProviderVertex, Credential: "secret-key"}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(encoded), fmt.Sprint(input), fmt.Sprintf("%+v %#v", input, input),
		fmt.Sprintf("%+v %#v", ProviderChange{Credential: "secret-key"}, ProviderChange{Credential: "secret-key"})} {
		if strings.Contains(text, "secret-key") {
			t.Errorf("the key is in %s", text)
		}
	}
}

func TestAProviderTakesUpItsVectorsAgain(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model", Key: "secret-key"})
	provider := g.connect(t, server, "model", "secret-key")
	first := g.space(t, provider)

	if err := g.server.Remove(g.ctx, g.admin, provider.Key); err != nil {
		t.Fatal(err)
	}
	if err := g.server.Remove(g.ctx, g.admin, provider.Key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
	var keys int
	if err := g.pool.QueryRow(g.ctx, `SELECT count(*) FROM carlina.ai_provider_credentials`).Scan(&keys); err != nil || keys != 0 {
		t.Fatalf("%d keys are left, %v", keys, err)
	}
	if _, err := g.worker.EmbedText(g.ctx, first, "a lighthouse"); !errors.Is(err, providers.ErrProviderNotConfigured) {
		t.Fatalf("work of a removed provider: %v", err)
	}
	if spaces, err := g.server.search.ListSpaces(g.ctx); err != nil || len(spaces) != 0 {
		t.Fatalf("spaces of a removed provider: %+v, %v", spaces, err)
	}

	again := g.connect(t, server, "model", "secret-key")
	if space := g.space(t, again); again.Key != provider.Key || space.ID != first.ID || space.Version != 1 {
		t.Fatalf("the same model again: %+v, want space %s", space, first.ID)
	}

	// Another model behind the same name gets the next version by itself, and the
	// former one its old place when it comes back.
	server.Load(testsupport.EmbeddingModel{Name: "model", Key: "secret-key", Weights: "new"})
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Models[0].Problem != ProblemModelChanged {
		t.Fatalf("a check of another model: %+v, %v", checked, err)
	}
	save := func() search.Space {
		t.Helper()
		if _, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "model", Endpoint: server.URL, TimeoutSeconds: 60}); err != nil {
			t.Fatal(err)
		}
		return g.space(t, provider)
	}
	if space := save(); space.ID == first.ID || space.Version != 2 {
		t.Fatalf("another model: %+v, want version 2", space)
	}
	server.Load(testsupport.EmbeddingModel{Name: "model", Key: "secret-key"})
	if space := save(); space.ID != first.ID {
		t.Fatalf("the former model: %+v, want space %s", space, first.ID)
	}
}

func TestInstructionsBelongToTheModel(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	connect := func(instruction *string) search.Space {
		t.Helper()
		provider, err := g.server.Connect(g.ctx, g.admin, NewProvider{
			Kind: search.ProviderOpenAIMultimodal, Endpoint: server.URL, Model: &NewModel{ID: "model", QueryInstruction: instruction},
		})
		if err != nil {
			t.Fatal(err)
		}
		space := g.space(t, provider)
		if err := g.server.Remove(g.ctx, g.admin, provider.Key); err != nil {
			t.Fatal(err)
		}
		return space
	}
	query, none := "task: search result | query:", ""
	with := connect(&query)
	if with.QueryInstruction != query {
		t.Fatalf("instruction = %q", with.QueryInstruction)
	}
	if again := connect(nil); again.ID != with.ID {
		t.Fatal("connecting without an instruction forgot the former one")
	}
	if without := connect(&none); without.ID == with.ID || without.QueryInstruction != "" {
		t.Fatalf("an empty instruction: %+v", without)
	}
}

func TestOnlyAnAdministratorChangesProviders(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	provider := g.connect(t, server, "model", "")
	if _, err := g.pool.Exec(g.ctx, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'signed_out'`); err != nil {
		t.Fatal(err)
	}
	if err := g.server.Remove(g.ctx, g.admin, provider.Key); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("removing after signing out: %v", err)
	}
	if _, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{
		Name: "Other", Endpoint: server.URL, TimeoutSeconds: 60,
	}); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("changing after signing out: %v", err)
	}
	if connected := g.providers(t); len(connected) != 1 || connected[0].Name != "model" {
		t.Fatalf("providers = %+v", connected)
	}
}

func TestChecksAreSavedAndStartAgainWithTheServer(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model", Key: "secret-key"})
	provider := g.connect(t, server, "model", "secret-key")
	expect := func(step string, state State, problem Problem) {
		t.Helper()
		if model := g.providers(t)[0].Models[0]; model.State != state || model.Problem != problem {
			t.Fatalf("%s: %+v, want %s %q", step, model, state, problem)
		}
	}
	if err := g.server.search.MarkSpacesUnverified(g.ctx); err != nil {
		t.Fatal(err)
	}
	expect("after a start", StateChecking, "")
	if results, err := g.server.CheckAll(g.ctx); err != nil || len(results) != 1 || !results[0].Healthy {
		t.Fatalf("first check: %+v, %v", results, err)
	}
	expect("after the first check", StateReady, "")
	server.Load(testsupport.EmbeddingModel{Name: "model", Key: "another"})
	if results, err := g.server.CheckAll(g.ctx); err != nil || results[0].Healthy {
		t.Fatalf("check with a key that is no longer valid: %+v, %v", results, err)
	}
	expect("with a key that is no longer valid", StateUnavailable, ProblemRejectedKey)
	server.Load(testsupport.EmbeddingModel{Name: "model", Key: "secret-key"})
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Models[0].State != StateReady {
		t.Fatalf("a check on request: %+v, %v", checked, err)
	}
	if _, err := g.server.Check(g.ctx, g.admin, "unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a check of an unknown provider: %v", err)
	}
}

func TestTheModelForSearchIsAnAdministratorsChoice(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	first := g.connect(t, server, "model", "").Models[0].SpaceID
	server.Load(testsupport.EmbeddingModel{Name: "another"})
	second := g.connect(t, server, "another", "").Models[0].SpaceID

	// The first model that is connected needs no choice.
	if models, err := g.server.SearchModels(g.ctx); err != nil || models.SpaceID != first || models.NextSpaceID != "" {
		t.Fatalf("models = %+v, %v", models, err)
	}
	if models, err := g.server.ChooseSearchModel(g.ctx, g.admin, second); err != nil || models.SpaceID != first || models.NextSpaceID != second {
		t.Fatalf("models after a choice = %+v, %v", models, err)
	}
	for spaceID, want := range map[string]error{"model": ErrInvalid, "00000000-0000-4000-8000-000000000001": ErrNotFound} {
		if _, err := g.server.ChooseSearchModel(g.ctx, g.admin, spaceID); !errors.Is(err, want) {
			t.Errorf("choosing %q: %v, want %v", spaceID, err, want)
		}
	}
	if len(g.providers(t)) != 2 {
		t.Fatal("the choice changed the providers")
	}
	if _, err := g.pool.Exec(g.ctx, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'signed_out'`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.server.ChooseSearchModel(g.ctx, g.admin, first); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("choosing after signing out: %v", err)
	}
}

// A computer has moved, and another one with the same model stands at the old address.
func TestAModelComesToAnAddressThatAnotherHasLeft(t *testing.T) {
	g := openGallery(t)
	reply := func(asked testsupport.ChatRequest) (int, string) { return http.StatusOK, asked.Colour() }
	first, second := testsupport.NewChatServer(t, reply), testsupport.NewChatServer(t, reply)
	input := NewProvider{Kind: search.ProviderOpenAICompatible, Endpoint: first, Model: &NewModel{ID: "model"}}
	moved, err := g.server.Connect(g.ctx, g.admin, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.server.Change(g.ctx, g.admin, moved.Key, ProviderChange{Name: "Moved", Endpoint: second, TimeoutSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	another, err := g.server.Connect(g.ctx, g.admin, input)
	if err != nil || another.Key == moved.Key || another.Endpoint != first || len(g.providers(t)) != 2 {
		t.Fatalf("the model at the old address: %+v, %v", another, err)
	}
	if _, err := g.server.Connect(g.ctx, g.admin, input); !errors.Is(err, ErrAlreadyConnected) {
		t.Errorf("connected twice: %v", err)
	}
}

func TestATestWaitsAsLongAsAPhotoMayTake(t *testing.T) {
	for timeout, want := range map[string]time.Duration{"60s": 5 * time.Minute, "10m": 20 * time.Minute, "1h": LongestTest} {
		if got := describingTestTimeout(providers.ProviderConfig{RequestTimeout: timeout}); got != want {
			t.Errorf("with %s for a photo: %s, want %s", timeout, got, want)
		}
	}
}

func TestAModelThatDescribesPhotosIsConnected(t *testing.T) {
	g := openGallery(t)
	var strict, broken atomic.Bool
	address := testsupport.NewChatServer(t, func(asked testsupport.ChatRequest) (int, string) {
		switch {
		case asked.Key != "secret-key":
			return http.StatusUnauthorized, ""
		case broken.Load():
			return http.StatusOK, "I would rather not."
		case asked.Form == "json_schema" && !strict.Load():
			return http.StatusBadRequest, ""
		}
		return http.StatusOK, asked.Colour()
	})
	atOnce := 3
	input := NewProvider{
		Kind: search.ProviderOpenAICompatible, Name: "At home", Endpoint: address + "/", Credential: "secret-key", Model: &NewModel{ID: "model"},
		DescribingOptions: DescribingOptions{AtOnce: &atOnce, Extra: json.RawMessage(`{"seed": 1}`)},
	}
	provider, err := g.server.Connect(g.ctx, g.admin, input)
	if err != nil {
		t.Fatal(err)
	}
	show := func(provider Provider) string {
		text, err := json.Marshal(provider)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(text), address, "ADDRESS")
	}
	shape := `{"key":"` + provider.Key + `","kind":"openai_compatible","name":"At home","endpoint":"ADDRESS","has_credential":true,"timeout_seconds":600,` +
		`"can_describe":true,"models":[],"describes":{"model":"model","at_once":3,"answer_tokens":8192,"extra":{"seed":1},"problem":""}}`
	if got := strings.ReplaceAll(show(provider), `{"seed": 1}`, `{"seed":1}`); got != shape {
		t.Fatalf("connected: %s\nwant: %s", got, shape)
	}
	if _, err := g.server.Connect(g.ctx, g.admin, input); !errors.Is(err, ErrAlreadyConnected) {
		t.Fatalf("connected twice: %v", err)
	}
	if describers, err := g.worker.Describers(g.ctx); err != nil || len(describers) != 1 || describers[0].Key != provider.Key || describers[0].AtOnce != 3 {
		t.Fatalf("describers = %+v, %v", describers, err)
	}
	if models, err := g.server.SearchModels(g.ctx); err != nil || models.SpaceID != "" {
		t.Fatalf("it is a model for search: %+v, %v", models, err)
	}
	saved := func() string {
		var answers string
		if err := g.pool.QueryRow(g.ctx, `SELECT value #>> '{providers,0,describes,answers}' FROM carlina.settings WHERE topic = 'ai'`).Scan(&answers); err != nil {
			t.Fatal(err)
		}
		return answers
	}
	if saved() != "json_object" {
		t.Fatalf("it answers with %s", saved())
	}

	// A check finds a better way to ask, or a problem.
	strict.Store(true)
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Describes.Problem != "" || saved() != "json_schema" {
		t.Fatalf("a check: %+v, %v, answers with %s", checked.Describes, err, saved())
	}
	broken.Store(true)
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Describes.Problem != ProblemUnusableAnswers || saved() != "json_schema" {
		t.Fatalf("a check of a broken model: %+v, %v", checked.Describes, err)
	}
	broken.Store(false)

	// What is left out of a change stays.
	changed, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "In the cellar", Endpoint: address, TimeoutSeconds: 3600})
	if err != nil || changed.Name != "In the cellar" || changed.TimeoutSeconds != 3600 || changed.Describes.AtOnce != 3 || len(changed.Describes.Extra) == 0 {
		t.Fatalf("changed = %+v, %v", changed, err)
	}
	one, long := 1, 20_000
	changed, err = g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "In the cellar", Endpoint: address, TimeoutSeconds: 3600,
		DescribingOptions: DescribingOptions{AtOnce: &one, AnswerTokens: &long, Extra: json.RawMessage(`{}`)}})
	if err != nil || changed.Describes.AtOnce != 1 || changed.Describes.AnswerTokens != long || len(changed.Describes.Extra) != 0 {
		t.Fatalf("changed = %+v, %v", changed.Describes, err)
	}
	if err := g.server.Remove(g.ctx, g.admin, provider.Key); err != nil || len(g.providers(t)) != 0 {
		t.Fatalf("remove: %v", err)
	}

	for name, change := range map[string]func(*NewProvider){
		"extra fields for search": func(input *NewProvider) { input.Kind = search.ProviderLlamaCPP },
		"no model":                func(input *NewProvider) { input.Model = nil },
		"too many at once":        func(input *NewProvider) { many := 100; input.AtOnce = &many },
		"no answer":               func(input *NewProvider) { none := 0; input.AnswerTokens = &none },
		"an endless answer":       func(input *NewProvider) { endless := 1_000_000; input.AnswerTokens = &endless },
		"a wait of two hours":     func(input *NewProvider) { input.TimeoutSeconds = 7200 },
	} {
		other := input
		change(&other)
		if _, err := g.server.Connect(g.ctx, g.admin, other); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

func TestAModelForASecondLookIsConnected(t *testing.T) {
	g := openGallery(t)
	var broken, slow atomic.Bool
	address := testsupport.NewJudgeServer(t, func(asked testsupport.JudgeRequest) (int, float64) {
		switch likely := asked.Judged(); {
		case asked.Key != "secret-key":
			return http.StatusUnauthorized, 0
		case broken.Load():
			return http.StatusOK, 0.5
		case likely >= 0:
			return http.StatusOK, likely
		}
		if slow.Load() {
			time.Sleep(20 * time.Millisecond)
		}
		return http.StatusOK, 0.3
	})
	input := NewProvider{Kind: search.ProviderSecondLook, Endpoint: strings.TrimSuffix(address, "/v1"), Credential: "secret-key", Model: &NewModel{ID: "model"}}
	provider, err := g.server.Connect(g.ctx, g.admin, input)
	if err != nil {
		t.Fatal(err)
	}
	if provider.Endpoint != address || provider.CanDescribe || len(provider.Models) != 0 || provider.Judges == nil || *provider.Judges != (JudgingModel{Model: "model", AtOnce: 4}) ||
		provider.Speed == nil || provider.Speed.PerSecond <= 0 || provider.Speed.AllSeconds != 0 {
		t.Fatalf("connected = %+v, %+v, %+v", provider, provider.Judges, provider.Speed)
	}
	if _, err := g.server.Connect(g.ctx, g.admin, input); !errors.Is(err, ErrAlreadyConnected) {
		t.Fatalf("connected twice: %v", err)
	}
	judges, err := g.worker.Judges(g.ctx)
	if err != nil || len(judges) != 1 || judges[0].Key != provider.Key || judges[0].Speed == nil {
		t.Fatalf("judges = %+v, %v", judges, err)
	}
	if likely, err := g.worker.Judge(g.ctx, judges[0], "words", []byte("a picture"), nil); err != nil || likely != 0.3 {
		t.Fatalf("likely = %v, %v", likely, err)
	}
	if models, err := g.server.SearchModels(g.ctx); err != nil || models.SpaceID != "" {
		t.Fatalf("it is a model for the first look: %+v, %v", models, err)
	}
	if describers, err := g.server.Describers(g.ctx); err != nil || len(describers) != 0 {
		t.Fatalf("it describes photos: %+v, %v", describers, err)
	}

	slow.Store(true)
	measured, err := g.server.Measure(g.ctx, g.admin, provider.Key)
	if err != nil || measured.Speed.PerSecond > 201 || measured.Speed.PerSecond >= provider.Speed.PerSecond {
		t.Fatalf("measured = %+v, %v, first %+v", measured.Speed, err, provider.Speed)
	}
	// What was measured stays when something else changes, and this address is still allowed
	// to have photos.
	two := 2
	changed, err := g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "At home", Endpoint: address, TimeoutSeconds: 30, DescribingOptions: DescribingOptions{AtOnce: &two}})
	if err != nil || changed.Name != "At home" || changed.Judges.AtOnce != 2 || changed.Speed == nil || changed.Speed.Speed != measured.Speed.Speed {
		t.Fatalf("changed = %+v, %+v, %v", changed, changed.Speed, err)
	}
	if after, err := g.worker.Judges(g.ctx); err != nil || after[0].ConfigDigest != judges[0].ConfigDigest {
		t.Errorf("its address counts as another one: %+v, %v", after, err)
	}

	// Another address is another computer.
	moved := testsupport.NewJudgeServer(t, func(asked testsupport.JudgeRequest) (int, float64) {
		return http.StatusOK, asked.Judged() * asked.Judged()
	})
	if changed, err = g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "At home", Endpoint: moved, Credential: "secret-key", TimeoutSeconds: 30}); err != nil ||
		changed.Speed == nil || changed.Speed.PerSecond <= measured.Speed.PerSecond {
		t.Fatalf("at another address: %+v, %v", changed.Speed, err)
	}
	if _, err = g.server.Change(g.ctx, g.admin, provider.Key, ProviderChange{Name: "At home", Endpoint: address, Credential: "secret-key", TimeoutSeconds: 30}); err != nil {
		t.Fatal(err)
	}

	broken.Store(true)
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Judges.Problem == "" {
		t.Errorf("a check of a broken model: %+v, %v", checked.Judges, err)
	}
	broken.Store(false)
	if checked, err := g.server.Check(g.ctx, g.admin, provider.Key); err != nil || checked.Judges.Problem != "" {
		t.Errorf("a check: %+v, %v", checked.Judges, err)
	}
	if err := g.server.Remove(g.ctx, g.admin, provider.Key); err != nil || len(g.providers(t)) != 0 {
		t.Fatalf("remove: %v", err)
	}
	if judges, err := g.worker.Judges(g.ctx); err != nil || len(judges) != 0 {
		t.Errorf("judges after removing it = %+v, %v", judges, err)
	}

	for name, change := range map[string]func(*NewProvider){
		"extra fields":       func(input *NewProvider) { input.Extra = json.RawMessage(`{"seed": 1}`) },
		"no model":           func(input *NewProvider) { input.Model = nil },
		"too many at once":   func(input *NewProvider) { many := 100; input.AtOnce = &many },
		"an unknown address": func(input *NewProvider) { input.Endpoint = "ftp://somewhere" },
	} {
		other := input
		change(&other)
		if _, err := g.server.Connect(g.ctx, g.admin, other); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// A model that works is connected, also if its server does not take all pictures of the speed
// test. Without any speed, nobody can choose it in a search.
func TestAModelIsConnectedWithoutItsSpeed(t *testing.T) {
	g := openGallery(t)
	var asked, from atomic.Int32
	address := testsupport.NewJudgeServer(t, func(request testsupport.JudgeRequest) (int, float64) {
		if likely := request.Judged(); likely >= 0 {
			return http.StatusOK, likely
		}
		if asked.Add(1) > from.Load() {
			return http.StatusTooManyRequests, 0
		}
		return http.StatusOK, 0.3
	})
	provider, err := g.server.Connect(g.ctx, g.admin, NewProvider{Kind: search.ProviderSecondLook, Endpoint: address, Model: &NewModel{ID: "model"}})
	if err != nil || provider.Speed != nil {
		t.Fatalf("connected = %+v, %v", provider.Speed, err)
	}
	change := ProviderChange{Name: "Other name", Endpoint: address, TimeoutSeconds: 60}
	if changed, err := g.server.Change(g.ctx, g.admin, provider.Key, change); err != nil || changed.Name != "Other name" || changed.Speed != nil {
		t.Errorf("changed = %+v, %v", changed, err)
	}
	if _, err := g.server.Measure(g.ctx, g.admin, provider.Key); problemOf(err) == "" {
		t.Errorf("a speed test without an answer: %v", err)
	}
	from.Store(asked.Load() + 10)
	if measured, err := g.server.Measure(g.ctx, g.admin, provider.Key); err != nil || measured.Speed == nil || measured.Speed.PerSecond <= 0 {
		t.Errorf("with ten answers: %+v, %v", measured.Speed, err)
	}
}

// Only a check says whether a model is still the same.
func TestASpeedTestDoesNotBringBackAnotherModel(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	provider := g.connect(t, server, "model", "")
	server.Load(testsupport.EmbeddingModel{Name: "model", Weights: "new"})
	checked, err := g.server.Check(g.ctx, g.admin, provider.Key)
	if err != nil || checked.Models[0].Problem == "" {
		t.Fatalf("checked = %+v, %v", checked.Models, err)
	}
	measured, err := g.server.Measure(g.ctx, g.admin, provider.Key)
	if err != nil || measured.Models[0] != checked.Models[0] {
		t.Errorf("after the speed test: %+v, %v, before %+v", measured.Models, err, checked.Models)
	}
	if working, err := g.server.search.WorkingModels(g.ctx); err != nil || len(working) != 0 {
		t.Errorf("working models = %+v, %v", working, err)
	}
}

func TestTheSpeedOfAModelForSearch(t *testing.T) {
	g := openGallery(t)
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	provider := g.connect(t, server, "model", "")
	if provider.Speed == nil || provider.Speed.PerSecond <= 0 {
		t.Fatalf("speed = %+v", provider.Speed)
	}
	space := g.space(t, provider)
	if measured, err := g.server.Measure(g.ctx, g.admin, provider.Key); err != nil || measured.Speed == nil {
		t.Fatalf("measured = %+v, %v", measured.Speed, err)
	}
	if after := g.space(t, provider); after.ID != space.ID || after.ProviderConfigDigest != space.ProviderConfigDigest {
		t.Errorf("a speed test has made another model of it: %+v, before %+v", after, space)
	}
	if _, err := g.server.Measure(g.ctx, g.admin, "unknown"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown provider: %v", err)
	}
	g.admin.SessionID = "00000000-0000-4000-8000-000000000001"
	if _, err := g.server.Measure(g.ctx, g.admin, provider.Key); err == nil {
		t.Error("somebody who is not signed in has changed it")
	}
}
