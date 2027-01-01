// Package aisettings keeps the AI providers that an administrator has connected.
// They are one saved record, in effect at once in every process, and their keys
// are encrypted in a table of their own.
package aisettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	topic = "ai"

	maximumNameLength        = 100
	maximumInstructionLength = 2000

	// testTimeout limits a whole test of a provider, which takes several requests.
	// A model on a slow computer may first have to be loaded.
	testTimeout = 5 * time.Minute
	// LongestTest is for a model that describes photos and may take as long as possible for
	// each of the two pictures.
	LongestTest = 2 * providers.LongestDescribingTimeout
)

var (
	ErrInvalid            = errors.New("the provider settings are not valid")
	ErrNotFound           = errors.New("the provider is not connected")
	ErrAlreadyConnected   = errors.New("the model is already connected")
	ErrCredentialRequired = errors.New("the key of the provider has to be entered again")
	ErrChangedMeanwhile   = errors.New("the provider was changed while it was being tested")
)

// TestError says why a provider did not pass its test.
type TestError struct {
	Problem Problem
	// Models are the names that the provider offers, if it has no model with the
	// requested one.
	Models []string
}

func (err *TestError) Error() string {
	return "the provider did not pass its test: " + string(err.Problem)
}

// Provider is what an administrator sees of a connected provider. Its key is
// never part of it.
type Provider struct {
	Key            string              `json:"key"`
	Kind           search.ProviderKind `json:"kind"`
	Name           string              `json:"name"`
	Endpoint       string              `json:"endpoint"`
	HasCredential  bool                `json:"has_credential"`
	TimeoutSeconds int                 `json:"timeout_seconds"`
	CanDescribe    bool                `json:"can_describe"`
	// Models are those for search.
	Models []Model `json:"models"`
	// Describes is the model of a provider that only describes photos.
	Describes *DescribingModel `json:"describes,omitempty"`
	// Judges is the model of a provider that only looks again at the results of a search.
	Judges *JudgingModel `json:"judges,omitempty"`
	// Speed is what the last test of it has shown.
	Speed *Speed `json:"speed,omitempty"`
}

// Speed is how fast a provider for search or for a second look was with generated
// pictures.
type Speed struct {
	providers.Speed
	// AllSeconds is how long a model for search would take for all photos.
	AllSeconds int64 `json:"all_seconds,omitempty"`
}

type Model struct {
	SpaceID   string  `json:"space_id"`
	Name      string  `json:"name"`
	Model     string  `json:"model"`
	Dimension int     `json:"dimension"`
	State     State   `json:"state"`
	Problem   Problem `json:"problem"`
}

type DescribingModel struct {
	Model  string `json:"model"`
	AtOnce int    `json:"at_once"`
	// AnswerTokens is how long an answer may be.
	AnswerTokens int `json:"answer_tokens"`
	// Extra are fields that the gallery adds to every request.
	Extra json.RawMessage `json:"extra,omitempty"`
	// Problem is what a check has just found, or that the key is missing. How the model
	// gets on with photos, the queue shows.
	Problem Problem `json:"problem"`
}

type JudgingModel struct {
	Model  string `json:"model"`
	AtOnce int    `json:"at_once"`
	// Problem is what a check has just found, or that the key is missing.
	Problem Problem `json:"problem"`
}

// State is what the last check of a model showed.
type State string

const (
	StateReady       State = "ready"
	StateChecking    State = "checking"
	StateUnavailable State = "unavailable"
)

// NewProvider describes a provider to connect. Only the kind is always needed:
// the address for everything but Google, the model for everything but the search
// service and Google, whose models are known.
type NewProvider struct {
	Kind           search.ProviderKind `json:"kind"`
	Name           string              `json:"name"`
	Endpoint       string              `json:"endpoint"`
	TimeoutSeconds int                 `json:"timeout_seconds"`
	Credential     Secret              `json:"credential"`
	Model          *NewModel           `json:"model"`
	DescribingOptions
}

// DescribingOptions are for a model that only describes photos, and the first of them also
// for a second look. What is left out stays as it is.
type DescribingOptions struct {
	AtOnce       *int            `json:"at_once"`
	AnswerTokens *int            `json:"answer_tokens"`
	Extra        json.RawMessage `json:"extra"`
}

func (options DescribingOptions) apply(config *providers.ProviderConfig) error {
	if config.Judges != nil && options.AnswerTokens == nil && options.Extra == nil {
		if options.AtOnce != nil {
			model := *config.Judges
			model.AtOnce = *options.AtOnce
			config.Judges = &model
		}
		return nil
	}
	if config.Describes == nil {
		if options.AtOnce != nil || options.AnswerTokens != nil || options.Extra != nil {
			return ErrInvalid
		}
		return nil
	}
	model := *config.Describes
	if options.AtOnce != nil {
		model.AtOnce = *options.AtOnce
	}
	if options.AnswerTokens != nil {
		if *options.AnswerTokens == 0 { // would become the usual number
			return ErrInvalid
		}
		model.AnswerTokens = *options.AnswerTokens
	}
	if options.Extra != nil {
		model.Extra = options.Extra
	}
	config.Describes = &model
	return nil
}

// NewModel names a model. Instructions that are left out are those that the
// model was last connected with.
type NewModel struct {
	ID                  string  `json:"id"`
	QueryInstruction    *string `json:"query_instruction"`
	DocumentInstruction *string `json:"document_instruction"`
}

// ProviderChange replaces what can be changed of a connected provider. Without a
// credential the kept key stays.
type ProviderChange struct {
	Name           string `json:"name"`
	Endpoint       string `json:"endpoint"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	Credential     Secret `json:"credential"`
	DescribingOptions
}

// Secret is a key that somebody typed. It stays out of logs and answers.
type Secret string

func (Secret) String() string               { return "(hidden)" }
func (Secret) GoString() string             { return "(hidden)" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"(hidden)"`), nil }

type record struct {
	Providers []providers.ProviderConfig `json:"providers"`
	// OwnLibraries are those where search came on together with the model of the gallery.
	OwnLibraries []string `json:"own_libraries,omitempty"`
}

func (saved record) find(key string) int {
	return slices.IndexFunc(saved.Providers, func(provider providers.ProviderConfig) bool { return provider.Key == key })
}

// has says whether the model of a provider is connected. For descriptions and for a second
// look, another computer with the same model is welcome.
func (saved record) has(config providers.ProviderConfig) bool {
	return slices.ContainsFunc(saved.Providers, func(provider providers.ProviderConfig) bool {
		if provider.Kind != config.Kind {
			return false
		}
		if config.Describes != nil {
			return provider.Describes.ID == config.Describes.ID && provider.Endpoint == config.Endpoint
		}
		if config.Judges != nil {
			return provider.Judges.ID == config.Judges.ID && provider.Endpoint == config.Endpoint
		}
		return slices.ContainsFunc(provider.Spaces, func(space providers.SpaceConfig) bool { return space.ModelID == config.Spaces[0].ModelID })
	})
}

// Service reads, tests and saves the connected providers, and uses them.
type Service struct {
	pool    *pgxpool.Pool
	cipher  *identity.CredentialCipher
	records *settings.Records
	search  *search.Repository
	own     *searchmodel.Model

	mutex    sync.Mutex
	latest   *connected
	fetching *modelfiles.Fetching // of the files of own
	// changingOwn is for one StartOwnModel or RemoveOwnModel at a time. Otherwise the end of
	// a removal could stop the download that somebody has started after it.
	changingOwn sync.Mutex
}

func New(pool *pgxpool.Pool, cipher *identity.CredentialCipher, searchRepository *search.Repository, own *searchmodel.Model) *Service {
	return &Service{
		pool: pool, cipher: cipher, records: settings.NewRecords(pool), search: searchRepository, own: own,
		fetching: modelfiles.NewFetching(own.Files),
	}
}

// connected is one saved version of the providers, ready for use.
type connected struct {
	version  int64
	record   record
	keys     map[string]storedKey
	registry *providers.Registry
	problems map[string]Problem // of the providers that are not in the registry
}

// current returns the providers as they are saved now. It asks the database for
// the version every time and rebuilds the providers only when it has changed.
// Whoever asks about the same version gets the same ones, also at the same time.
func (service *Service) current(ctx context.Context) (*connected, error) {
	version, err := service.records.Version(ctx, topic)
	if err != nil {
		return nil, err
	}
	service.mutex.Lock()
	latest := service.latest
	service.mutex.Unlock()
	if latest != nil && latest.version == version {
		return latest, nil
	}
	fresh, err := service.load(ctx)
	if err != nil {
		return nil, err
	}
	service.mutex.Lock()
	defer service.mutex.Unlock()
	if service.latest == nil || service.latest.version < fresh.version {
		service.latest = fresh
	}
	return service.latest, nil
}

func (service *Service) load(ctx context.Context) (*connected, error) {
	// One statement, so that the keys belong to the providers read with them.
	rows, err := service.pool.Query(ctx, `
		SELECT setting.version, setting.value, credential.provider_key, credential.nonce, credential.ciphertext
		FROM carlina.settings AS setting
		LEFT JOIN carlina.ai_provider_credentials AS credential ON true
		WHERE setting.topic = $1`, topic)
	if err != nil {
		return nil, fmt.Errorf("read the AI providers: %w", err)
	}
	fresh := &connected{keys: map[string]storedKey{}, problems: map[string]Problem{}, registry: providers.NewRegistry()}
	fresh.registry.Own = service.own
	var version int64
	var value []byte
	var providerKey *string
	var nonce, ciphertext []byte
	if _, err := pgx.ForEachRow(rows, []any{&version, &value, &providerKey, &nonce, &ciphertext}, func() error {
		if fresh.version == 0 {
			fresh.version = version
			if err := json.Unmarshal(value, &fresh.record); err != nil {
				return err
			}
		}
		if providerKey != nil {
			fresh.keys[*providerKey] = storedKey{nonce: slices.Clone(nonce), ciphertext: slices.Clone(ciphertext)}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the AI providers: %w", err)
	}

	// A provider that cannot be used is left out. The others go on.
	for _, provider := range fresh.record.Providers {
		var credential []byte
		stored, hasKey := fresh.keys[provider.Key]
		if hasKey {
			if credential, err = service.openKey(provider, stored); err != nil {
				stored.lost = true
				fresh.keys[provider.Key] = stored
			}
		}
		if stored.lost || !hasKey && provider.Kind == search.ProviderVertex {
			fresh.problems[provider.Key] = ProblemCredentialRequired
		} else if err := fresh.registry.Add(provider, credential); err != nil {
			fresh.problems[provider.Key] = ProblemFailed
		}
		clear(credential)
	}
	return fresh, nil
}

// Registry returns the providers that can be used now.
func (service *Service) Registry(ctx context.Context) (*providers.Registry, error) {
	current, err := service.current(ctx)
	if err != nil {
		return nil, err
	}
	return current.registry, nil
}

// Describers returns the providers that can describe photos now.
func (service *Service) Describers(ctx context.Context) ([]providers.VisionProvider, error) {
	registry, err := service.Registry(ctx)
	if err != nil {
		return nil, err
	}
	return registry.VisionProviders(), nil
}

// Judges returns the models that can look again at the results of a search now.
func (service *Service) Judges(ctx context.Context) ([]providers.Judge, error) {
	registry, err := service.Registry(ctx)
	if err != nil {
		return nil, err
	}
	return registry.Judges(), nil
}

// Judge says how likely a picture is what somebody means with some words.
func (service *Service) Judge(ctx context.Context, judge providers.Judge, words string, picture []byte, authorize func(context.Context) error) (float64, error) {
	registry, err := service.Registry(ctx)
	if err != nil {
		return 0, err
	}
	return registry.Judge(ctx, judge.Key, judge.ConfigDigest, words, picture, authorize)
}

// EmbedText turns a query into a vector with the providers as they are now.
func (service *Service) EmbedText(ctx context.Context, space search.Space, text string) ([]float32, error) {
	registry, err := service.Registry(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", search.ErrEmbeddingUnavailable, err)
	}
	return registry.EmbedText(ctx, space, text)
}

// EmbedImage turns a photo into a vector with the providers as they are now.
func (service *Service) EmbedImage(ctx context.Context, space search.Space, mediaType string, data []byte) ([]float32, error) {
	registry, err := service.Registry(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", search.ErrEmbeddingUnavailable, err)
	}
	return registry.EmbedImage(ctx, space, mediaType, data)
}

// Providers lists the connected providers and how their last check went.
func (service *Service) Providers(ctx context.Context) ([]Provider, error) {
	current, err := service.current(ctx)
	if err != nil {
		return nil, err
	}
	spaces, err := service.search.CheckedSpaces(ctx)
	if err != nil {
		return nil, err
	}
	photos := 0
	if slices.ContainsFunc(current.record.Providers, func(config providers.ProviderConfig) bool { return config.Speed != nil && len(config.Spaces) != 0 }) {
		if photos, _, err = previews.Speed(ctx, service.pool, false); err != nil {
			return nil, err
		}
	}
	result := make([]Provider, 0, len(current.record.Providers))
	for _, config := range current.record.Providers {
		stored, hasKey := current.keys[config.Key]
		timeout, _ := time.ParseDuration(config.RequestTimeout)
		provider := Provider{
			Key: config.Key, Kind: config.Kind, Name: config.DisplayName, Endpoint: config.Endpoint,
			HasCredential: hasKey && !stored.lost, TimeoutSeconds: int(timeout / time.Second),
			CanDescribe: config.Kind == search.ProviderVertex || config.Describes != nil, Models: make([]Model, 0, len(config.Spaces)),
		}
		if model := config.Describes; model != nil {
			provider.Describes = &DescribingModel{
				Model: model.ID, AtOnce: model.AtOnce, AnswerTokens: model.AnswerTokens, Extra: model.Extra, Problem: current.problems[config.Key],
			}
		}
		if model := config.Judges; model != nil {
			provider.Judges = &JudgingModel{Model: model.ID, AtOnce: model.AtOnce, Problem: current.problems[config.Key]}
		}
		if config.Speed != nil {
			provider.Speed = &Speed{Speed: *config.Speed}
			if len(config.Spaces) != 0 && config.Speed.PerSecond > 0 {
				provider.Speed.AllSeconds = int64(math.Ceil(float64(photos) / config.Speed.PerSecond))
			}
		}
		for _, space := range config.Spaces {
			model := Model{Name: space.DisplayName, Model: space.ModelID, Dimension: space.Dimension, State: StateChecking}
			index := slices.IndexFunc(spaces, func(checked search.CheckedSpace) bool {
				return checked.ProviderKey == config.Key && checked.Key == space.Key && checked.Version == space.Version
			})
			if index >= 0 {
				model.SpaceID = spaces[index].ID
				switch {
				case spaces[index].Works:
					model.State = StateReady
				case spaces[index].Checked:
					model.State, model.Problem = StateUnavailable, Problem(spaces[index].Problem)
				}
			}
			if problem, broken := current.problems[config.Key]; broken {
				model.State, model.Problem = StateUnavailable, problem
			}
			provider.Models = append(provider.Models, model)
		}
		result = append(result, provider)
	}
	return result, nil
}

func (service *Service) provider(ctx context.Context, key string) (Provider, error) {
	all, err := service.Providers(ctx)
	if err != nil {
		return Provider{}, err
	}
	for _, provider := range all {
		if provider.Key == key {
			return provider, nil
		}
	}
	return Provider{}, ErrNotFound
}

// SearchModels says which of the models answers searches, and how far a change to
// another one has got.
func (service *Service) SearchModels(ctx context.Context) (search.SearchModels, error) {
	return service.search.Models(ctx)
}

// ChooseSearchModel makes a connected model the one for search in all libraries.
func (service *Service) ChooseSearchModel(ctx context.Context, actor settings.Actor, spaceID string) (search.SearchModels, error) {
	err := service.records.Change(ctx, actor, topic, func(ctx context.Context, transaction pgx.Tx, saved []byte) (any, error) {
		return json.RawMessage(saved), service.search.ChooseModelTx(ctx, transaction, search.Actor(actor), spaceID)
	})
	switch {
	case errors.Is(err, search.ErrInvalidInput):
		return search.SearchModels{}, ErrInvalid
	case errors.Is(err, search.ErrNotFound):
		return search.SearchModels{}, ErrNotFound
	case err != nil:
		return search.SearchModels{}, err
	}
	return service.SearchModels(ctx)
}

// Check tries one provider again and returns it with the outcome.
func (service *Service) Check(ctx context.Context, actor settings.Actor, key string) (Provider, error) {
	current, err := service.current(ctx)
	if err != nil {
		return Provider{}, err
	}
	if index := current.record.find(key); index >= 0 && len(current.record.Providers[index].Spaces) == 0 {
		return service.checkWays(ctx, actor, current, current.record.Providers[index])
	}
	if _, err := service.check(ctx, key); err != nil {
		return Provider{}, err
	}
	return service.provider(ctx, key)
}

// CheckAll tries every connected provider and saves the outcomes.
func (service *Service) CheckAll(ctx context.Context) ([]providers.ProbeResult, error) {
	return service.check(ctx, "")
}

func (service *Service) check(ctx context.Context, key string) ([]providers.ProbeResult, error) {
	// The spaces come first. A provider that changes after that has another digest,
	// so nothing about the former one is saved for it.
	spaces, err := service.search.ListSpaces(ctx)
	if err != nil {
		return nil, err
	}
	current, err := service.current(ctx)
	if err != nil {
		return nil, err
	}
	if key != "" && current.record.find(key) < 0 {
		return nil, ErrNotFound
	}
	if key != "" {
		spaces = slices.DeleteFunc(spaces, func(space search.Space) bool { return space.ProviderKey != key })
	}
	results := make([]providers.ProbeResult, len(spaces))
	group, groupContext := errgroup.WithContext(ctx)
	group.SetLimit(2)
	for index, space := range spaces {
		group.Go(func() error {
			result := providers.ProbeResult{ProviderKey: space.ProviderKey, Kind: space.ProviderKind, Code: "provider.unusable"}
			problem, broken := current.problems[space.ProviderKey]
			if !broken {
				testContext, cancel := context.WithTimeout(groupContext, testTimeout)
				result = current.registry.Probe(testContext, space)
				cancel()
				problem = problemFor(result.Code)
			}
			results[index] = result
			if err := groupContext.Err(); err != nil {
				return err
			}
			switch result.Code {
			case "provider.not_configured", "provider.config_mismatch", "provider.space_mismatch":
				return nil // Changed since the providers were read, so this says nothing about it.
			}
			err := service.search.RecordSpaceProbe(groupContext, space.ID,
				space.ProviderConfigDigest, space.DefinitionDigest, string(problem))
			if errors.Is(err, search.ErrConflict) || errors.Is(err, search.ErrNotFound) {
				return nil // Changed or removed during the check.
			}
			return err
		})
	}
	return results, group.Wait()
}

// normalized checks what somebody typed and returns the provider to test.
func (input NewProvider) normalized() (providers.ProviderConfig, error) {
	config, builtin := providers.Builtin(input.Kind)
	if builtin != (input.Model == nil) {
		return providers.ProviderConfig{}, ErrInvalid
	}
	if !builtin {
		id := strings.TrimSpace(input.Model.ID)
		if id == "" || len(id) > providers.MaximumModelNameLength || !printable(id) {
			return providers.ProviderConfig{}, ErrInvalid
		}
		config = providers.ProviderConfig{Kind: input.Kind, DisplayName: shortened(id, maximumNameLength), RequestTimeout: "60s"}
		switch input.Kind {
		case search.ProviderOpenAICompatible:
			config.RequestTimeout = "10m"
			config.Describes = &providers.DescribingModel{ID: id, AtOnce: 1}
		case search.ProviderSecondLook:
			config.Judges = &providers.JudgingModel{ID: id, AtOnce: providers.UsualJudgingAtOnce}
		default:
			config.Spaces = []providers.SpaceConfig{{ModelID: id}}
		}
	}
	if err := input.apply(&config); err != nil {
		return providers.ProviderConfig{}, err
	}
	name, timeout := input.Name, input.TimeoutSeconds
	if strings.TrimSpace(name) == "" {
		name = config.DisplayName
	}
	if timeout == 0 {
		preset, _ := time.ParseDuration(config.RequestTimeout)
		timeout = int(preset / time.Second)
	}
	return withTransport(config, name, input.Endpoint, timeout)
}

// withTransport replaces what can be changed later.
func withTransport(config providers.ProviderConfig, name, endpoint string, timeoutSeconds int) (providers.ProviderConfig, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maximumNameLength || !printable(name) ||
		timeoutSeconds < 1 || timeoutSeconds > int(providers.LongestTimeout(config.Kind)/time.Second) {
		return providers.ProviderConfig{}, ErrInvalid
	}
	endpoint, err := providers.NormalizeEndpoint(config.Kind, endpoint)
	if err != nil {
		return providers.ProviderConfig{}, ErrInvalid
	}
	config.DisplayName, config.Endpoint = name, endpoint
	config.RequestTimeout = (time.Duration(timeoutSeconds) * time.Second).String()
	return config, nil
}

func printable(text string) bool {
	return utf8.ValidString(text) && strings.IndexFunc(text, func(character rune) bool { return !unicode.IsPrint(character) }) < 0
}

func shortened(text string, limit int) string {
	if characters := []rune(text); len(characters) > limit {
		return string(characters[:limit])
	}
	return text
}
