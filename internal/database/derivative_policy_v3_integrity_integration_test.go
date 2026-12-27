//go:build integration

package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// TestDerivativePolicyV3SidecarRejectsMalformedCanonicalWitnessPostgreSQL
// inserts roots and sidecars directly so malformed policy facts are rejected
// by schema 58 before an activation or historical-work trigger can use them.
func TestDerivativePolicyV3SidecarRejectsMalformedCanonicalWitnessPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := applyMigrationsThrough(ctx, p, 58); err != nil {
		t.Fatalf("apply migrations through schema 58: %v", err)
	}

	definition, err := derivativepolicy.Build(derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	var canonical map[string]json.RawMessage
	if err := json.Unmarshal(definition.CanonicalJSON, &canonical); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name              string
		preferredFormat   string
		catalogueFormat   string
		jpegCompatibility string
		fallbackFormats   string
		quality           string
		canonicalChanges  map[string]json.RawMessage
	}{
		{
			name:              "scalar jpeg versus canonical empty fallback array",
			preferredFormat:   "avif",
			catalogueFormat:   "jpeg",
			jpegCompatibility: "catalogue",
			fallbackFormats:   "jpeg",
			quality:           "balanced",
			canonicalChanges: map[string]json.RawMessage{
				"fallback_formats": json.RawMessage(`[]`),
			},
		},
		{
			name:              "recommended scalar shape witness",
			preferredFormat:   "jxl",
			catalogueFormat:   "jxl",
			jpegCompatibility: "on_demand",
			fallbackFormats:   "jpeg",
			quality:           "maximum",
			canonicalChanges: map[string]json.RawMessage{
				"preferred_format":   json.RawMessage(`"jxl"`),
				"catalogue_format":   json.RawMessage(`"jxl"`),
				"jpeg_compatibility": json.RawMessage(`"on_demand"`),
				"quality":            json.RawMessage(`"maximum"`),
			},
		},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			malformedDocument := make(map[string]json.RawMessage, len(canonical))
			for key, value := range canonical {
				malformedDocument[key] = append(json.RawMessage(nil), value...)
			}
			for key, value := range test.canonicalChanges {
				malformedDocument[key] = value
			}
			malformedJSON, err := json.Marshal(malformedDocument)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(malformedJSON)
			digestText := hex.EncodeToString(digest[:])
			key := "v3-integrity-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(index)

			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			var policyID string
			if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_policies(policy_key,version,name,definition_digest) VALUES($1,3,$1,$2) RETURNING policy_id::text`, key, digestText).Scan(&policyID); err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, `INSERT INTO carlina.derivative_policy_v3_definitions(policy_id,selection_mode,preferred_format,catalogue_format,jpeg_compatibility,fallback_formats,quality,definition,canonical_definition,definition_digest) VALUES($1::uuid,'recommended',$2,$3,$4,$5,$6,$7::jsonb,$7,$8)`, policyID, test.preferredFormat, test.catalogueFormat, test.jpegCompatibility, test.fallbackFormats, test.quality, malformedJSON, digestText)
			if err == nil {
				t.Fatal("malformed v3 sidecar insert unexpectedly succeeded")
			}
			assertPostgresCode(t, err, "23514")
		})
	}
}
