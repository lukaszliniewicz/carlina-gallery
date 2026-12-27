package nextcloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

type validationCleanupStoreFake struct {
	failed bool
	calls  int
	seen   identity.ValidationCleanupAuthority
	claim  string
}

func (store *validationCleanupStoreFake) RevalidateNextcloudOriginValidationCleanup(_ context.Context, authority identity.ValidationCleanupAuthority, claimID string) error {
	store.calls++
	store.seen = authority
	store.claim = claimID
	if store.failed {
		return identity.ErrConflict
	}
	return nil
}

type validationCleanupRoundTripper func(*http.Request) (*http.Response, error)

func (roundTripper validationCleanupRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}

func TestValidationCleanupBindingHasOnlyDeleteAndClose(t *testing.T) {
	typeOfBinding := reflect.TypeOf((*ValidationCleanupBinding)(nil)).Elem()
	if typeOfBinding.NumMethod() != 2 || typeOfBinding.Method(0).Name != "Close" || typeOfBinding.Method(1).Name != "Delete" {
		t.Fatalf("ValidationCleanupBinding methods = %v, want only Close/Delete", typeOfBinding)
	}
}

func TestValidationCleanupGateDeletesWithOnlyBoundSecretAndWipesBuffers(t *testing.T) {
	store := &validationCleanupStoreFake{}
	claim := validCleanupClaimForTest()
	callerPassword := claim.AppPassword
	var transportCalls int
	var gotMethod, gotPath, gotUser string
	var gotDeadline time.Time
	gate, err := newValidationCleanupGate(store, 90*time.Second, validationCleanupGateOptions{
		makeClient: func(candidate nextcloudorigin.CandidateFence, timeout time.Duration, options boundClientOptions) (*Client, error) {
			if timeout != validationCleanupDeleteTimeout || options.Preflight == nil || candidate != claim.Authority.Candidate {
				return nil, errors.New("unexpected cleanup client input")
			}
			baseURL, parseErr := url.Parse(candidate.CanonicalOrigin)
			if parseErr != nil {
				return nil, parseErr
			}
			return &Client{baseURL: baseURL, userAgent: defaultUserAgent, httpClient: &http.Client{Transport: validationCleanupRoundTripper(func(request *http.Request) (*http.Response, error) {
				transportCalls++
				gotMethod, gotPath = request.Method, request.URL.Path
				gotUser, _, _ = request.BasicAuth()
				gotDeadline, _ = request.Context().Deadline()
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{}}}`))}, nil
			})}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := gate.Bind(context.Background(), claim)
	if err != nil {
		t.Fatal("Bind failed for exact synthetic claim")
	}
	if !allZero(callerPassword) {
		t.Fatal("Bind did not wipe the supplied plaintext buffer")
	}
	if err = binding.Delete(context.Background()); err != nil {
		t.Fatal("Delete failed for exact synthetic claim")
	}
	if gotMethod != http.MethodDelete || gotPath != "/ocs/v2.php/core/apppassword" || gotUser != claim.Authority.LoginName || transportCalls != 1 {
		t.Fatalf("remote call = method %q path %q user %q calls %d", gotMethod, gotPath, gotUser, transportCalls)
	}
	if gotDeadline.IsZero() || time.Until(gotDeadline) > validationCleanupDeleteTimeout+time.Second || gotDeadline.After(claim.ExpiresAt.Add(-5*time.Second)) {
		t.Fatalf("DELETE deadline %v exceeded configured or lease bound", gotDeadline)
	}
	clientBinding := binding.(*validationCleanupBinding)
	ownedPassword := clientBinding.appPassword
	if len(ownedPassword) == 0 || allZero(ownedPassword) {
		t.Fatal("binding did not retain an isolated password copy until Close")
	}
	if store.calls != 2 || store.claim != claim.ClaimID || store.seen != claim.Authority {
		t.Fatalf("preflight calls=%d claim-match=%t authority-match=%t", store.calls, store.claim == claim.ClaimID, store.seen == claim.Authority)
	}
	if err = binding.Close(); err != nil {
		t.Fatal(err)
	}
	if !allZero(ownedPassword) || clientBinding.appPassword != nil {
		t.Fatal("Close did not wipe and release the binding-owned password")
	}
	if err = binding.Close(); err != nil {
		t.Fatal("Close is not idempotent")
	}
	if err = binding.Delete(context.Background()); !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("Delete after Close = %v, want closed failure", err)
	}
}

func TestValidationCleanupGateNeverFollowsDeleteRedirects(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
	}{
		{name: "301", status: http.StatusMovedPermanently},
		{name: "302", status: http.StatusFound},
		{name: "303", status: http.StatusSeeOther},
		{name: "307", status: http.StatusTemporaryRedirect},
		{name: "308", status: http.StatusPermanentRedirect},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &validationCleanupStoreFake{}
			claim := validCleanupClaimForTest()
			callerPassword := claim.AppPassword
			expectedPassword := string(claim.AppPassword)
			var calls int
			var method, path string
			var authMatched bool
			gate, err := newValidationCleanupGate(store, time.Minute, validationCleanupGateOptions{
				makeClient: func(candidate nextcloudorigin.CandidateFence, timeout time.Duration, options boundClientOptions) (*Client, error) {
					if candidate != claim.Authority.Candidate || timeout != validationCleanupDeleteTimeout || options.Preflight == nil {
						return nil, errors.New("unexpected validation cleanup client input")
					}
					baseURL, parseErr := url.Parse(candidate.CanonicalOrigin)
					if parseErr != nil {
						return nil, parseErr
					}
					transport := validationCleanupRoundTripper(func(request *http.Request) (*http.Response, error) {
						calls++
						method, path = request.Method, request.URL.Path
						user, password, ok := request.BasicAuth()
						authMatched = ok && user == claim.Authority.LoginName && password == expectedPassword
						response := &http.Response{StatusCode: test.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
						response.Header.Set("Location", candidate.CanonicalOrigin+"/redirected-delete-target")
						return response, nil
					})
					return &Client{baseURL: baseURL, userAgent: defaultUserAgent, httpClient: &http.Client{Transport: transport}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			bindingValue, err := gate.Bind(context.Background(), claim)
			if err != nil {
				t.Fatalf("Bind failed: %v", err)
			}
			binding := bindingValue.(*validationCleanupBinding)
			if !allZero(callerPassword) {
				t.Fatal("Bind did not wipe the supplied plaintext buffer")
			}
			if err = binding.Delete(context.Background()); !errors.Is(err, ErrOriginUnavailable) {
				t.Fatalf("Delete redirect status %d error=%v, want closed failure", test.status, err)
			}
			if calls != 1 || method != http.MethodDelete || path != "/ocs/v2.php/core/apppassword" || !authMatched {
				t.Fatalf("redirect status %d forwarded requests=%d method=%q path=%q authenticated=%t",
					test.status, calls, method, path, authMatched)
			}
			if store.calls != 2 {
				t.Fatalf("redirect status %d logical preflight count=%d, want bind plus DELETE", test.status, store.calls)
			}
			ownedPassword := binding.appPassword
			if len(ownedPassword) == 0 || allZero(ownedPassword) {
				t.Fatal("binding did not retain its isolated secret until Close")
			}
			if err = binding.Close(); err != nil {
				t.Fatal(err)
			}
			if !allZero(ownedPassword) || binding.appPassword != nil {
				t.Fatal("Close did not wipe and release the binding-owned password")
			}
		})
	}
}

func TestValidationCleanupGateRejectsMalformedStaleAndChangedClaimsBeforeTransport(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*identity.ValidationCleanupClaim, *validationCleanupStoreFake)
		wantDB int
	}{
		{name: "malformed authority", mutate: func(claim *identity.ValidationCleanupClaim, _ *validationCleanupStoreFake) {
			claim.Authority.CleanupID = "bad"
		}},
		{name: "hash mismatch", mutate: func(claim *identity.ValidationCleanupClaim, _ *validationCleanupStoreFake) {
			claim.Authority.SecretHash = strings.Repeat("0", 64)
		}},
		{name: "expired claim", mutate: func(claim *identity.ValidationCleanupClaim, _ *validationCleanupStoreFake) {
			claim.ExpiresAt = time.Now().Add(4 * time.Second)
		}},
		{name: "stale owner", mutate: func(_ *identity.ValidationCleanupClaim, store *validationCleanupStoreFake) { store.failed = true }, wantDB: 1},
		{name: "changed target", mutate: func(claim *identity.ValidationCleanupClaim, store *validationCleanupStoreFake) {
			claim.Authority.Candidate.LifecycleGeneration++
			store.failed = true
		}, wantDB: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &validationCleanupStoreFake{}
			claim := validCleanupClaimForTest()
			var factoryCalls int
			gate, err := newValidationCleanupGate(store, time.Second, validationCleanupGateOptions{
				makeClient: func(nextcloudorigin.CandidateFence, time.Duration, boundClientOptions) (*Client, error) {
					factoryCalls++
					return &Client{}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			test.mutate(&claim, store)
			binding, bindErr := gate.Bind(context.Background(), claim)
			if bindErr == nil || binding != nil || factoryCalls != 0 || store.calls != test.wantDB {
				t.Fatalf("Bind=(%T,%v) factory=%d revalidate=%d, want rejected before transport", binding, bindErr, factoryCalls, store.calls)
			}
			if !allZero(claim.AppPassword) {
				t.Fatal("rejected Bind did not wipe supplied plaintext")
			}
		})
	}
}

func TestValidationCleanupGatePreflightsLogicalRequestsAndPhysicalDials(t *testing.T) {
	store := &validationCleanupStoreFake{}
	claim := validCleanupClaimForTest()
	var captured boundClientOptions
	gate, err := newValidationCleanupGate(store, 10*time.Second, validationCleanupGateOptions{
		makeClient: func(candidate nextcloudorigin.CandidateFence, timeout time.Duration, options boundClientOptions) (*Client, error) {
			captured = options
			return newBoundClient(candidate.CanonicalOrigin, networkPolicy(candidate.NetworkPolicy), timeout, options)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	bindingValue, err := gate.Bind(context.Background(), claim)
	if err != nil {
		t.Fatal("Bind failed for exact synthetic claim")
	}
	binding := bindingValue.(*validationCleanupBinding)
	if captured.Preflight == nil {
		t.Fatal("strict client did not receive a preflight")
	}
	client := binding.client
	request, err := http.NewRequest(http.MethodDelete, "https://cloud.example.test/ocs/v2.php/core/apppassword", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	logical := preflightRoundTripper{next: validationCleanupRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
	}), preflight: captured.Preflight}
	if _, err = logical.RoundTrip(request); err != nil {
		t.Fatalf("logical preflight request failed: %v", err)
	}
	if store.calls != 2 { // Bind plus logical request.
		t.Fatalf("store revalidation calls after logical request = %d, want 2", store.calls)
	}
	store.failed = true
	transport := client.httpClient.Transport.(preflightRoundTripper).next.(*http.Transport)
	_, err = transport.DialContext(context.Background(), "tcp", "cloud.example.test:443")
	if !errors.Is(err, ErrOriginUnavailable) {
		t.Fatalf("physical-dial preflight error = %v, want closed denial", err)
	}
	if store.calls != 3 {
		t.Fatalf("store revalidation calls after physical dial = %d, want 3", store.calls)
	}
	_ = binding.Close()
}

func validCleanupClaimForTest() identity.ValidationCleanupClaim {
	password := []byte(strings.Repeat("p", 24))
	hash := sha256.Sum256(password)
	candidate := nextcloudorigin.CandidateFence{Fence: nextcloudorigin.Fence{
		OriginID: "00000000-0000-4000-8000-0000000000a1", OriginRevisionID: "00000000-0000-4000-8000-0000000000a2",
		LifecycleRevisionID: "00000000-0000-4000-8000-0000000000a3", LifecycleGeneration: 1,
		AuthorityGeneration: 1, AuthorityGenerationID: "00000000-0000-4000-8000-0000000000a4",
		AuthorityDigest: strings.Repeat("a", 64), CanonicalOrigin: "https://cloud.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic,
		State: nextcloudorigin.LifecycleStaged, ValidationState: nextcloudorigin.ValidationUnvalidated,
	}}
	candidate.DefinitionDigest, _ = nextcloudorigin.DefinitionDigest(candidate.CanonicalOrigin, candidate.NetworkPolicy)
	return identity.ValidationCleanupClaim{Authority: identity.ValidationCleanupAuthority{
		CleanupID: "00000000-0000-4000-8000-0000000000a5", AttemptID: "00000000-0000-4000-8000-0000000000a6",
		LoginName: "cleanup-user", SecretHash: hex.EncodeToString(hash[:]), Candidate: candidate,
	}, ClaimID: "00000000-0000-4000-8000-0000000000a7", ExpiresAt: time.Now().Add(2 * time.Minute), AppPassword: password}
}
