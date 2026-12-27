package search

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestMaintenanceReadyAtCoalescesQuietMaximumAndMinimum(t *testing.T) {
	t.Parallel()
	origin := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	recent := origin.Add(-time.Minute)
	for _, test := range []struct {
		name  string
		quiet time.Duration
		last  *time.Time
		want  time.Duration
	}{
		{"quiet", 10 * time.Second, nil, 40 * time.Second},
		{"continuous burst capped", 6 * time.Minute, nil, 5 * time.Minute},
		{"minimum start interval", 0, &recent, 4 * time.Minute},
		{"maximum still respects minimum", 6 * time.Minute, &origin, 5 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := maintenanceReadyAt(origin, origin.Add(test.quiet), test.last)
			if want := origin.Add(test.want); !got.Equal(want) {
				t.Fatalf("due=%s want %s", got, want)
			}
		})
	}
}

func TestCPUProcessingScopeDigestIsCanonicalAndTracksScope(t *testing.T) {
	t.Parallel()
	scopes := []embeddingSourceScope{
		{Processing: source.ProcessingSelectionSnapshot{SourceBindingID: "00000000-0000-4000-8000-000000000002", Purpose: source.ProcessingEmbedding, Generation: 2, PolicyID: "00000000-0000-4000-8000-000000000003"}},
		{Processing: source.ProcessingSelectionSnapshot{SourceBindingID: "00000000-0000-4000-8000-000000000001", Purpose: source.ProcessingEmbedding}},
	}
	first, err := cpuProcessingScopeDigest(scopes)
	if err != nil {
		t.Fatal(err)
	}
	reversed, err := cpuProcessingScopeDigest([]embeddingSourceScope{scopes[1], scopes[0]})
	if err != nil {
		t.Fatal(err)
	}
	if first != reversed || !digestPattern.MatchString(first) {
		t.Fatalf("canonical digest mismatch: %s %s", first, reversed)
	}
	scopes[0].Processing.Generation++
	changed, err := cpuProcessingScopeDigest(scopes)
	if err != nil {
		t.Fatal(err)
	}
	if changed == first {
		t.Fatal("generation change lost")
	}
	scopes[0].Processing.PolicyID = ""
	reset, err := cpuProcessingScopeDigest(scopes)
	if err != nil {
		t.Fatal(err)
	}
	if reset == changed {
		t.Fatal("policy reset lost")
	}
	nilDigest, err := cpuProcessingScopeDigest(nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyDigest, err := cpuProcessingScopeDigest([]embeddingSourceScope{})
	if err != nil || nilDigest != emptyDigest {
		t.Fatalf("empty canonicalization: %s %s %v", nilDigest, emptyDigest, err)
	}
}
