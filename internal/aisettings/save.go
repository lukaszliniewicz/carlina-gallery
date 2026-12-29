package aisettings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// Connect tests a provider and saves it if it passes. A model that was connected
// before takes up its old place, so that its vectors count again.
func (service *Service) Connect(ctx context.Context, actor settings.Actor, input NewProvider) (Provider, error) {
	config, err := input.normalized()
	if err != nil {
		return Provider{}, err
	}
	credential := strings.TrimSpace(string(input.Credential))
	if config.Kind == search.ProviderVertex && credential == "" {
		return Provider{}, ErrCredentialRequired
	}
	modelID := config.Spaces[0].ModelID
	current, err := service.current(ctx)
	if err != nil {
		return Provider{}, err
	}
	if current.record.hasModel(config.Kind, modelID) {
		return Provider{}, ErrAlreadyConnected
	}
	if input.Model != nil {
		config.Key = newProviderKey(config.Kind, modelID)
		remembered, err := service.search.RememberedSpaces(ctx, config.Key)
		if err != nil {
			return Provider{}, err
		}
		var latest search.RememberedSpace
		if len(remembered) != 0 {
			latest = remembered[0]
		}
		space := &config.Spaces[0]
		space.QueryInstruction = instruction(input.Model.QueryInstruction, latest.QueryInstruction)
		space.DocumentInstruction = instruction(input.Model.DocumentInstruction, latest.DocumentInstruction)
		if len(space.QueryInstruction) > maximumInstructionLength || len(space.DocumentInstruction) > maximumInstructionLength ||
			config.Kind != search.ProviderLlamaCPP && space.DocumentInstruction != "" {
			return Provider{}, ErrInvalid
		}
		if config, err = measured(ctx, config, []byte(credential), remembered); err != nil {
			return Provider{}, err
		}
	} else if config, err = verified(ctx, config, []byte(credential)); err != nil {
		return Provider{}, err
	}
	err = service.save(ctx, actor, config, credential, func(saved *record, _ map[string]storedKey) error {
		if saved.hasModel(config.Kind, modelID) || saved.find(config.Key) >= 0 {
			return ErrAlreadyConnected
		}
		saved.Providers = append(saved.Providers, config)
		return nil
	})
	if err != nil {
		return Provider{}, err
	}
	return service.provider(ctx, config.Key)
}

// Change tests a connected provider with other settings and saves them if it
// passes. A kept key is only ever used for the address that it was entered for.
func (service *Service) Change(ctx context.Context, actor settings.Actor, key string, input ProviderChange) (Provider, error) {
	current, err := service.load(ctx)
	if err != nil {
		return Provider{}, err
	}
	index := current.record.find(key)
	if index < 0 {
		return Provider{}, ErrNotFound
	}
	former := current.record.Providers[index]
	config, err := withTransport(former, input.Name, input.Endpoint, input.TimeoutSeconds)
	if err != nil {
		return Provider{}, err
	}
	stored, hasKey := current.keys[key]
	credential := strings.TrimSpace(string(input.Credential))
	material := []byte(credential)
	if credential == "" && hasKey {
		if stored.lost || config.Endpoint != former.Endpoint {
			return Provider{}, ErrCredentialRequired
		}
		if material, err = service.openKey(former, stored); err != nil {
			return Provider{}, ErrCredentialRequired
		}
	}
	defer clear(material)
	_, builtin := providers.Builtin(config.Kind)
	referenced := !slices.ContainsFunc(config.Spaces, func(space providers.SpaceConfig) bool { return space.Reference == nil })
	var kept providers.ProviderConfig
	if builtin || referenced {
		kept, err = verified(ctx, config, material)
	}
	if builtin || referenced && err == nil {
		config = kept
	} else {
		// The server may hold another model under the same name by now, or at the
		// new address. Measuring it again shows whether the vectors still fit.
		var remembered []search.RememberedSpace
		if remembered, err = service.search.RememberedSpaces(ctx, key); err == nil {
			config, err = measured(ctx, config, material, remembered)
		}
	}
	if err != nil {
		return Provider{}, err
	}
	err = service.save(ctx, actor, config, credential, func(saved *record, keys map[string]storedKey) error {
		index := saved.find(key)
		if index < 0 {
			return ErrNotFound
		}
		if !reflect.DeepEqual(saved.Providers[index], former) || !bytes.Equal(keys[key].ciphertext, stored.ciphertext) {
			return ErrChangedMeanwhile
		}
		saved.Providers[index] = config
		return nil
	})
	if err != nil {
		return Provider{}, err
	}
	return service.provider(ctx, key)
}

// Remove forgets a provider and its key. What it has computed stays.
func (service *Service) Remove(ctx context.Context, actor settings.Actor, key string) error {
	return service.records.Change(ctx, actor, topic, func(ctx context.Context, transaction pgx.Tx, value []byte) (any, error) {
		var saved record
		if err := json.Unmarshal(value, &saved); err != nil {
			return nil, fmt.Errorf("read the AI providers: %w", err)
		}
		index := saved.find(key)
		if index < 0 {
			return nil, ErrNotFound
		}
		if _, err := transaction.Exec(ctx, `
			DELETE FROM carlina.ai_provider_credentials WHERE provider_key = $1`, key); err != nil {
			return nil, fmt.Errorf("delete the key of an AI provider: %w", err)
		}
		if err := service.search.RetireProviderTx(ctx, transaction, key); err != nil {
			return nil, err
		}
		saved.Providers = slices.Delete(saved.Providers, index, index+1)
		return saved, nil
	})
}

// save writes the providers, the key and the search tables together. The
// callback puts the tested provider in its place, unless the saved providers
// have changed too much since the test began.
func (service *Service) save(ctx context.Context, actor settings.Actor, config providers.ProviderConfig, credential string,
	place func(*record, map[string]storedKey) error,
) error {
	err := service.records.Change(ctx, actor, topic, func(ctx context.Context, transaction pgx.Tx, value []byte) (any, error) {
		var saved record
		if err := json.Unmarshal(value, &saved); err != nil {
			return nil, fmt.Errorf("read the AI providers: %w", err)
		}
		keys, err := readKeys(ctx, transaction)
		if err != nil {
			return nil, err
		}
		if err := place(&saved, keys); err != nil {
			return nil, err
		}
		if credential != "" {
			if err := service.sealKey(ctx, transaction, config, []byte(credential)); err != nil {
				return nil, err
			}
		}
		// The digest that fences the work of this provider covers its key.
		material := []byte(credential)
		if stored, exists := keys[config.Key]; exists && credential == "" {
			if material, err = service.openKey(config, stored); err != nil {
				return nil, ErrCredentialRequired
			}
		}
		defer clear(material)
		registry := providers.NewRegistry()
		if err := registry.Add(config, material); err != nil {
			return nil, err
		}
		definition, spaces := registry.Definitions(config.Key)
		return saved, service.search.SaveProviderTx(ctx, transaction, definition, spaces)
	})
	if errors.Is(err, search.ErrConflict) {
		return ErrChangedMeanwhile
	}
	return err
}

// verified tries a provider whose model is known, or was measured before.
func verified(ctx context.Context, config providers.ProviderConfig, credential []byte) (providers.ProviderConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, TestTimeout)
	defer cancel()
	config, err := providers.Verify(ctx, config, credential)
	return config, testOutcome(err)
}

// measured tries a provider with any other model and finds out which space its
// vectors belong to: a remembered one if the model still answers the same, or
// else the next version.
func measured(ctx context.Context, config providers.ProviderConfig, credential []byte,
	remembered []search.RememberedSpace,
) (providers.ProviderConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, TestTimeout)
	defer cancel()
	space, err := providers.Measure(ctx, config, credential)
	if err != nil {
		return providers.ProviderConfig{}, testOutcome(err)
	}
	space.Key, space.Version = config.Key, 1
	for _, former := range remembered {
		space.Version = max(space.Version, former.Version+1)
	}
	for _, former := range remembered {
		same := space
		same.Version = former.Version
		digest, err := providers.DefinitionDigest(config.Kind, same)
		if err != nil {
			return providers.ProviderConfig{}, err
		}
		if digest == former.DefinitionDigest {
			space = same
			break
		}
	}
	config.Spaces = []providers.SpaceConfig{space}
	return config, nil
}

// instruction prefers what somebody typed, even if it is empty.
func instruction(typed *string, former string) string {
	if typed == nil {
		return former
	}
	return strings.TrimSpace(*typed)
}

// testOutcome puts a failed test into the words of the API. Errors that are not
// an answer of the provider mean that the settings cannot be used at all.
func testOutcome(err error) error {
	var failed *providers.ProviderError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &failed):
		return &TestError{Problem: problemFor(failed.Code), Models: failed.Models}
	case errors.Is(err, providers.ErrInvalidCredential):
		return &TestError{Problem: ProblemRejectedKey}
	default:
		return ErrInvalid
	}
}

var notInProviderKey = regexp.MustCompile(`[^a-z0-9]+`)

// newProviderKey is the same whenever the same model is connected, so that it
// takes up its old place. The hash keeps two models apart whose names look alike.
func newProviderKey(kind search.ProviderKind, modelID string) string {
	name := strings.Trim(notInProviderKey.ReplaceAllString(strings.ToLower(modelID), "-"), "-")
	hash := sha256.Sum256([]byte(string(kind) + "\x00" + modelID))
	return "model-" + strings.TrimRight(name[:min(len(name), 60)], "-") + "-" + hex.EncodeToString(hash[:4])
}

// storedKey is the encrypted key of a provider.
type storedKey struct {
	nonce, ciphertext []byte
	lost              bool // it was cleared, or cannot be opened for the saved address
}

func readKeys(ctx context.Context, transaction pgx.Tx) (map[string]storedKey, error) {
	rows, err := transaction.Query(ctx, `SELECT provider_key, nonce, ciphertext FROM carlina.ai_provider_credentials`)
	if err != nil {
		return nil, fmt.Errorf("read the keys of the AI providers: %w", err)
	}
	keys := map[string]storedKey{}
	var providerKey string
	var stored storedKey
	if _, err := pgx.ForEachRow(rows, []any{&providerKey, &stored.nonce, &stored.ciphertext}, func() error {
		keys[providerKey] = storedKey{nonce: slices.Clone(stored.nonce), ciphertext: slices.Clone(stored.ciphertext)}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the keys of the AI providers: %w", err)
	}
	return keys, nil
}

func (service *Service) openKey(provider providers.ProviderConfig, stored storedKey) ([]byte, error) {
	purpose, err := credentialpurpose.AIProvider(provider.Key, provider.Endpoint)
	if err != nil {
		return nil, err
	}
	return service.cipher.Open(purpose, stored.nonce, stored.ciphertext)
}

func (service *Service) sealKey(ctx context.Context, transaction pgx.Tx, provider providers.ProviderConfig, credential []byte) error {
	purpose, err := credentialpurpose.AIProvider(provider.Key, provider.Endpoint)
	if err != nil {
		return err
	}
	nonce, ciphertext, err := service.cipher.Seal(purpose, credential)
	if err != nil {
		return fmt.Errorf("encrypt the key of an AI provider: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.ai_provider_credentials (provider_key, nonce, ciphertext)
		VALUES ($1, $2, $3)
		ON CONFLICT (provider_key) DO UPDATE SET nonce = EXCLUDED.nonce, ciphertext = EXCLUDED.ciphertext`,
		provider.Key, nonce, ciphertext); err != nil {
		return fmt.Errorf("save the key of an AI provider: %w", err)
	}
	return nil
}
