package identity

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var _ BootstrapService = (*Repository)(nil)

func TestBootstrapTokenDomainsAndValidation(t *testing.T) {
	t.Parallel()
	proof, proofHash, err := newBootstrapToken(bootstrapProofHashV1)
	if err != nil {
		t.Fatal(err)
	}
	cookie, cookieHash, err := newBootstrapToken(bootstrapCookieHashV1)
	if err != nil {
		t.Fatal(err)
	}
	if !validOpaqueSecret(proof) || !validOpaqueSecret(cookie) {
		t.Fatalf("generated bootstrap tokens must use the bounded opaque form")
	}
	if proofHash != hashBootstrapToken(bootstrapProofHashV1, proof) || cookieHash != hashBootstrapToken(bootstrapCookieHashV1, cookie) {
		t.Fatal("bootstrap token hash is not reproducible")
	}
	if hashBootstrapToken(bootstrapProofHashV1, proof) == hashBootstrapToken(bootstrapCookieHashV1, proof) {
		t.Fatal("proof and cookie domains must not cross-wire")
	}
	for _, invalid := range []string{"", proof[:len(proof)-1], proof + "x", strings.Repeat("!", 43)} {
		if validOpaqueSecret(invalid) {
			t.Errorf("validOpaqueSecret(%q) accepted malformed bootstrap credential", invalid)
		}
	}
}

func TestBootstrapRequestIDBoundsAndStateProjection(t *testing.T) {
	t.Parallel()
	if got, err := normalizeBootstrapRequestID(" request-42 "); err != nil || got != "request-42" {
		t.Fatalf("normalizeBootstrapRequestID() = %q, %v", got, err)
	}
	for _, requestID := range []string{strings.Repeat("x", 129), "line\nbreak"} {
		if _, err := normalizeBootstrapRequestID(requestID); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeBootstrapRequestID(%q) = %v", requestID, err)
		}
	}

	now := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	issued := bootstrapPair{proof: bootstrapProofRow{State: "issued", ProofExpiresAt: now.Add(time.Second)}}
	if bootstrapPairExpired(issued, now) {
		t.Fatal("unexpired issued proof projected as expired")
	}
	claimed := bootstrapPair{
		proof:   bootstrapProofRow{State: "claimed", ProofExpiresAt: now.Add(time.Minute)},
		session: bootstrapSessionRow{ID: "session", State: "claimed", ExpiresAt: now.Add(time.Second)},
	}
	if bootstrapPairExpired(claimed, now) || !bootstrapPairExpired(claimed, now.Add(time.Second)) {
		t.Fatal("claimed bootstrap expiry projection is incorrect")
	}
}

func TestBootstrapProofVerificationProjection(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	issued := bootstrapPair{proof: bootstrapProofRow{ID: "proof", State: "issued", ProofExpiresAt: now.Add(2 * bootstrapProofVerificationMinimumRemaining)}}
	if !bootstrapProofVerificationUsable(issued, []bootstrapPair{issued}, now) {
		t.Fatal("current issued proof with useful lifetime was not usable")
	}
	for _, test := range []struct {
		name    string
		pair    bootstrapPair
		pending []bootstrapPair
	}{
		{name: "near expiry", pair: bootstrapPair{proof: bootstrapProofRow{ID: "proof", State: "issued", ProofExpiresAt: now.Add(bootstrapProofVerificationMinimumRemaining)}}, pending: []bootstrapPair{issued}},
		{name: "claimed", pair: bootstrapPair{proof: bootstrapProofRow{ID: "proof", State: "claimed", ProofExpiresAt: now.Add(time.Hour), SessionID: "session"}, session: bootstrapSessionRow{ID: "session", State: "claimed", ExpiresAt: now.Add(time.Minute)}}, pending: []bootstrapPair{issued}},
		{name: "rotated old proof", pair: issued, pending: []bootstrapPair{{proof: bootstrapProofRow{ID: "new", State: "issued", ProofExpiresAt: now.Add(time.Hour)}}}},
		{name: "multiple pending", pair: issued, pending: []bootstrapPair{issued, {proof: bootstrapProofRow{ID: "other", State: "issued", ProofExpiresAt: now.Add(time.Hour)}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if bootstrapProofVerificationUsable(test.pair, test.pending, now) {
				t.Fatal("non-current proof was projected usable")
			}
		})
	}
}
