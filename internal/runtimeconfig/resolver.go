package runtimeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// Snapshot is an immutable active-runtime identity plus its already-built
// registry. Registry is intentionally excluded from JSON so a caller cannot
// accidentally serialize its adapter state.
type Snapshot struct {
	ActivationGeneration int64               `json:"activation_generation"`
	RevisionID           string              `json:"revision_id"`
	RuntimeDigest        string              `json:"runtime_digest"`
	DefinitionSetDigest  string              `json:"definition_set_digest"`
	AdapterBuild         string              `json:"adapter_build"`
	Registry             *providers.Registry `json:"-"`
}

func (snapshot Snapshot) String() string {
	return fmt.Sprintf("runtimeconfig.Snapshot{ActivationGeneration:%d RevisionID:%q RuntimeDigest:%q DefinitionSetDigest:%q AdapterBuild:%q Registry:<redacted>}",
		snapshot.ActivationGeneration, snapshot.RevisionID, snapshot.RuntimeDigest, snapshot.DefinitionSetDigest,
		snapshot.AdapterBuild)
}

func (snapshot Snapshot) GoString() string { return snapshot.String() }

func (snapshot Snapshot) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ActivationGeneration int64  `json:"activation_generation"`
		RevisionID           string `json:"revision_id"`
		RuntimeDigest        string `json:"runtime_digest"`
		DefinitionSetDigest  string `json:"definition_set_digest"`
		AdapterBuild         string `json:"adapter_build"`
	}{snapshot.ActivationGeneration, snapshot.RevisionID, snapshot.RuntimeDigest, snapshot.DefinitionSetDigest,
		snapshot.AdapterBuild})
}

type cacheKey struct {
	generation          int64
	revisionID          string
	runtimeDigest       string
	definitionSetDigest string
	adapterBuild        string
}

// Resolver is the sole database-backed active provider source. Its one-entry
// cache is valid only for the full immutable activation tuple, including a
// rollback's newly allocated activation generation.
type Resolver struct {
	settings     *settings.Repository
	adapterBuild string

	mutex sync.RWMutex
	key   cacheKey
	cache *Snapshot
}

func NewResolver(settingsRepository *settings.Repository, adapterBuild string) (*Resolver, error) {
	if settingsRepository == nil || !adapterBuildPattern.MatchString(adapterBuild) {
		return nil, fmt.Errorf("runtime configuration resolver requires settings repository")
	}
	return &Resolver{settings: settingsRepository, adapterBuild: adapterBuild}, nil
}

func (resolver *Resolver) Resolve(ctx context.Context) (Snapshot, error) {
	if resolver == nil || resolver.settings == nil {
		return Snapshot{}, ErrResolutionFailed
	}
	active, err := resolver.settings.ReadActiveRuntime(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrResolutionFailed, err)
	}
	if active.ActivationGeneration == 0 {
		return Snapshot{}, settings.ErrInactive
	}
	if active.RevisionID == nil || active.RuntimeDigest == nil || active.DefinitionSetDigest == nil ||
		active.AdapterBuild == nil {
		return Snapshot{}, ErrResolutionFailed
	}
	if *active.AdapterBuild != resolver.adapterBuild {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrResolutionFailed, ErrRevalidationRequired)
	}
	safeKey := cacheKey{
		generation: active.ActivationGeneration, revisionID: *active.RevisionID,
		runtimeDigest: *active.RuntimeDigest, definitionSetDigest: *active.DefinitionSetDigest,
		adapterBuild: *active.AdapterBuild,
	}
	resolver.mutex.RLock()
	if resolver.cache != nil && resolver.key == safeKey {
		resolved := *resolver.cache
		resolver.mutex.RUnlock()
		return resolved, nil
	}
	resolver.mutex.RUnlock()

	var resolved Snapshot
	err = resolver.settings.WithActiveRuntime(ctx, func(runtime settings.ResolvedRuntime, materials []settings.RuntimeSecretMaterial) error {
		key := cacheKey{
			generation: runtime.ActivationGeneration(), revisionID: runtime.Revision().ID,
			runtimeDigest: runtime.RuntimeDigest(), definitionSetDigest: runtime.DefinitionSetDigest(),
			adapterBuild: runtime.AdapterBuild(),
		}
		candidate, err := buildRuntimeCandidate(runtime, materials)
		if err != nil {
			return err
		}
		if candidate.definitionSetDigest != key.definitionSetDigest ||
			candidate.revisionID != key.revisionID || candidate.runtimeDigest != key.runtimeDigest ||
			key.adapterBuild != resolver.adapterBuild {
			return ErrResolutionFailed
		}
		fresh := Snapshot{
			ActivationGeneration: key.generation, RevisionID: key.revisionID,
			RuntimeDigest: key.runtimeDigest, DefinitionSetDigest: key.definitionSetDigest,
			AdapterBuild: key.adapterBuild,
			Registry:     candidate.registry,
		}
		resolved, err = resolver.installSnapshot(key, fresh)
		return err
	})
	if err != nil {
		if err == settings.ErrInactive {
			return Snapshot{}, settings.ErrInactive
		}
		return Snapshot{}, fmt.Errorf("%w: %w", ErrResolutionFailed, err)
	}
	return resolved, nil
}

// Registry returns the providers that can be used now, none if nothing is
// activated.
func (resolver *Resolver) Registry(ctx context.Context) (*providers.Registry, error) {
	snapshot, err := resolver.Resolve(ctx)
	if errors.Is(err, settings.ErrInactive) {
		return &providers.Registry{}, nil
	}
	return snapshot.Registry, err
}

// EmbedText turns a query into a vector with the providers as they are now.
func (resolver *Resolver) EmbedText(ctx context.Context, space search.Space, text string) ([]float32, error) {
	registry, err := resolver.Registry(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", search.ErrEmbeddingUnavailable, err)
	}
	return registry.EmbedText(ctx, space, text)
}

// EmbedImage turns a photo into a vector with the providers as they are now.
func (resolver *Resolver) EmbedImage(ctx context.Context, space search.Space, mediaType string, data []byte) ([]float32, error) {
	registry, err := resolver.Registry(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", search.ErrEmbeddingUnavailable, err)
	}
	return registry.EmbedImage(ctx, space, mediaType, data)
}

// installSnapshot prevents a slow resolver that started before a newer
// activation from replacing the process cache with an older generation. The
// slow caller may still finish with the immutable snapshot it started with;
// publication fences remain responsible for rejecting stale long-running work.
func (resolver *Resolver) installSnapshot(key cacheKey, fresh Snapshot) (Snapshot, error) {
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()

	if resolver.cache != nil {
		switch {
		case resolver.key == key:
			return *resolver.cache, nil
		case resolver.key.generation > key.generation:
			return fresh, nil
		case resolver.key.generation == key.generation:
			// One activation generation can identify only one immutable tuple.
			// Treat any same-generation disagreement as torn authority.
			return Snapshot{}, ErrResolutionFailed
		}
	}
	resolver.key = key
	resolver.cache = &fresh
	return fresh, nil
}
