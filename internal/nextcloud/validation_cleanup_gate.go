package nextcloud

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

const validationCleanupDeleteTimeout = 30 * time.Second

var validationCleanupUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type validationCleanupStore interface {
	RevalidateNextcloudOriginValidationCleanup(context.Context, identity.ValidationCleanupAuthority, string) error
}

// ValidationCleanupBinding deliberately exposes only the exact one-time
// deletion operation and resource cleanup. It cannot start or publish flows.
type ValidationCleanupBinding interface {
	Delete(context.Context) error
	Close() error
}

type validationCleanupBinder interface {
	Bind(context.Context, identity.ValidationCleanupClaim) (ValidationCleanupBinding, error)
}

type validationCleanupClientFactory func(nextcloudorigin.CandidateFence, time.Duration, boundClientOptions) (*Client, error)

type validationCleanupGateOptions struct {
	makeClient   validationCleanupClientFactory
	boundOptions boundClientOptions
}

// ValidationCleanupGate creates a fresh strict transport for a durable
// validation-deletion claim. It does not cache clients or idle connections.
type ValidationCleanupGate struct {
	store        validationCleanupStore
	timeout      time.Duration
	makeClient   validationCleanupClientFactory
	boundOptions boundClientOptions
}

func NewValidationCleanupGate(store validationCleanupStore, timeout time.Duration) (*ValidationCleanupGate, error) {
	if store == nil || timeout < time.Second || timeout > 2*time.Minute {
		return nil, ErrOriginUnavailable
	}
	return newValidationCleanupGate(store, timeout, validationCleanupGateOptions{})
}

func newValidationCleanupGate(store validationCleanupStore, timeout time.Duration, options validationCleanupGateOptions) (*ValidationCleanupGate, error) {
	if store == nil || timeout < time.Second || timeout > 2*time.Minute {
		return nil, ErrOriginUnavailable
	}
	if options.makeClient == nil {
		options.makeClient = func(candidate nextcloudorigin.CandidateFence, requestTimeout time.Duration, clientOptions boundClientOptions) (*Client, error) {
			return newBoundClient(candidate.CanonicalOrigin, networkPolicy(candidate.NetworkPolicy), requestTimeout, clientOptions)
		}
	}
	return &ValidationCleanupGate{store: store, timeout: timeout, makeClient: options.makeClient, boundOptions: options.boundOptions}, nil
}

// Bind verifies the claim's plaintext and immutable candidate before creating
// a transport. The passed plaintext buffer is wiped on every path.
func (gate *ValidationCleanupGate) Bind(ctx context.Context, claim identity.ValidationCleanupClaim) (ValidationCleanupBinding, error) {
	if gate == nil || ctx == nil || gate.store == nil || gate.makeClient == nil || !validValidationCleanupClaim(claim) {
		wipeBytes(claim.AppPassword)
		return nil, ErrOriginUnavailable
	}
	if _, ok := validationCleanupDeleteDeadline(time.Now().UTC(), claim.ExpiresAt); !ok {
		wipeBytes(claim.AppPassword)
		return nil, ErrOriginUnavailable
	}
	if err := gate.store.RevalidateNextcloudOriginValidationCleanup(ctx, claim.Authority, claim.ClaimID); err != nil {
		wipeBytes(claim.AppPassword)
		return nil, ErrOriginUnavailable
	}
	password := append([]byte(nil), claim.AppPassword...)
	wipeBytes(claim.AppPassword)
	binding := &validationCleanupBinding{gate: gate, authority: claim.Authority, claimID: claim.ClaimID, expiresAt: claim.ExpiresAt, appPassword: password}
	options := gate.boundOptions
	options.Preflight = func(preflightContext context.Context) error { return gate.preflight(preflightContext, binding) }
	client, err := gate.makeClient(claim.Authority.Candidate, minDuration(gate.timeout, validationCleanupDeleteTimeout), options)
	if err != nil || client == nil || client.httpClient == nil {
		if client != nil && client.httpClient != nil {
			client.httpClient.CloseIdleConnections()
		}
		_ = binding.Close()
		return nil, ErrOriginUnavailable
	}
	// This capability may issue exactly one DELETE. Go's default redirect
	// policy can rewrite DELETE to GET for 301/302/303 responses and forward
	// same-origin authorization, so this fresh client never follows redirects.
	client.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	binding.mu.Lock()
	binding.client = client
	binding.mu.Unlock()
	return binding, nil
}

func (gate *ValidationCleanupGate) preflight(ctx context.Context, binding *validationCleanupBinding) error {
	if ctx == nil || binding == nil || binding.isClosed() {
		return ErrOriginUnavailable
	}
	if _, ok := validationCleanupDeleteDeadline(time.Now().UTC(), binding.expiresAt); !ok {
		return ErrOriginUnavailable
	}
	if err := gate.store.RevalidateNextcloudOriginValidationCleanup(ctx, binding.authority, binding.claimID); err != nil {
		return ErrOriginUnavailable
	}
	return nil
}

type validationCleanupBinding struct {
	gate        *ValidationCleanupGate
	authority   identity.ValidationCleanupAuthority
	claimID     string
	expiresAt   time.Time
	appPassword []byte

	mu     sync.Mutex
	client *Client
	closed bool
	used   bool
}

func (binding *validationCleanupBinding) Delete(ctx context.Context) error {
	if binding == nil || ctx == nil {
		return ErrOriginUnavailable
	}
	binding.mu.Lock()
	if binding.closed || binding.used || binding.client == nil || len(binding.appPassword) < 16 {
		binding.mu.Unlock()
		return ErrOriginUnavailable
	}
	binding.used = true
	client := binding.client
	password := append([]byte(nil), binding.appPassword...)
	binding.mu.Unlock()
	defer wipeBytes(password)
	deadline, ok := validationCleanupDeleteDeadline(time.Now().UTC(), binding.expiresAt)
	if !ok {
		return ErrOriginUnavailable
	}
	deleteContext, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := deleteContext.Err(); err != nil {
		return ErrOriginUnavailable
	}
	if err := binding.gate.preflight(deleteContext, binding); err != nil {
		return ErrOriginUnavailable
	}
	err := client.DeleteAppPassword(deleteContext, binding.authority.LoginName, password)
	if err != nil {
		return ErrOriginUnavailable
	}
	return nil
}

func (binding *validationCleanupBinding) Close() error {
	if binding == nil {
		return nil
	}
	binding.mu.Lock()
	if binding.closed {
		binding.mu.Unlock()
		return nil
	}
	binding.closed = true
	wipeBytes(binding.appPassword)
	binding.appPassword = nil
	client := binding.client
	binding.client = nil
	binding.mu.Unlock()
	if client != nil && client.httpClient != nil {
		client.httpClient.CloseIdleConnections()
	}
	return nil
}

func (binding *validationCleanupBinding) isClosed() bool {
	if binding == nil {
		return true
	}
	binding.mu.Lock()
	defer binding.mu.Unlock()
	return binding.closed
}

func validValidationCleanupClaim(claim identity.ValidationCleanupClaim) bool {
	authority := claim.Authority
	candidate := authority.Candidate
	if !validationCleanupUUID.MatchString(authority.CleanupID) || !validationCleanupUUID.MatchString(authority.AttemptID) ||
		!validationCleanupUUID.MatchString(claim.ClaimID) || strings.TrimSpace(authority.LoginName) != authority.LoginName ||
		authority.LoginName == "" || len(authority.LoginName) > 512 || !utf8.ValidString(authority.LoginName) ||
		!lowerSHA256(authority.SecretHash) || len(claim.AppPassword) < 16 || len(claim.AppPassword) > 4096 ||
		!utf8.Valid(claim.AppPassword) || subtle.ConstantTimeCompare([]byte(secretSHA256(claim.AppPassword)), []byte(authority.SecretHash)) != 1 ||
		!validationCleanupUUID.MatchString(candidate.OriginID) || !validationCleanupUUID.MatchString(candidate.OriginRevisionID) ||
		!validationCleanupUUID.MatchString(candidate.LifecycleRevisionID) || !validationCleanupUUID.MatchString(candidate.AuthorityGenerationID) ||
		candidate.AuthorityGeneration < 1 || candidate.LifecycleGeneration < 1 || !lowerSHA256(candidate.AuthorityDigest) ||
		!lowerSHA256(candidate.DefinitionDigest) || !nextcloudorigin.ValidCanonicalOrigin(candidate.CanonicalOrigin) ||
		candidate.State != nextcloudorigin.LifecycleStaged || (candidate.NetworkPolicy != nextcloudorigin.NetworkPublic && candidate.NetworkPolicy != nextcloudorigin.NetworkPrivateLAN) ||
		!((candidate.ValidationState == nextcloudorigin.ValidationUnvalidated && candidate.ValidationID == 0) ||
			(candidate.ValidationState == nextcloudorigin.ValidationFailed && candidate.ValidationID > 0)) {
		return false
	}
	digest, err := nextcloudorigin.DefinitionDigest(candidate.CanonicalOrigin, candidate.NetworkPolicy)
	return err == nil && digest == candidate.DefinitionDigest
}

func validationCleanupDeleteDeadline(now, expiresAt time.Time) (time.Time, bool) {
	if now.IsZero() || expiresAt.IsZero() || !expiresAt.After(now.Add(5*time.Second)) {
		return time.Time{}, false
	}
	deadline := now.Add(validationCleanupDeleteTimeout)
	leaseDeadline := expiresAt.Add(-5 * time.Second)
	if leaseDeadline.Before(deadline) {
		deadline = leaseDeadline
	}
	return deadline, deadline.After(now)
}

func lowerSHA256(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func secretSHA256(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func wipeBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
