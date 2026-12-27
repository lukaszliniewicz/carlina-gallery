package capturetime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPureResolverResolvesExactTZifCandidates(t *testing.T) {
	t.Parallel()
	resolver := testResolver(t, "Europe/Warsaw", "Australia/Lord_Howe", "Pacific/Apia", "UTC")

	tests := []struct {
		name       string
		zone       string
		local      string
		status     ResolutionStatus
		instant    string
		offsetMins int
	}{
		{name: "warsaw normal", zone: "Europe/Warsaw", local: "2024-01-15T12:34:56", status: StatusResolved, instant: "2024-01-15T11:34:56Z", offsetMins: 60},
		{name: "warsaw overlap", zone: "Europe/Warsaw", local: "2024-10-27T02:30:00", status: StatusAmbiguous},
		{name: "warsaw gap", zone: "Europe/Warsaw", local: "2024-03-31T02:30:00", status: StatusNonexistent},
		{name: "lord howe overlap", zone: "Australia/Lord_Howe", local: "2024-04-07T01:45:00", status: StatusAmbiguous},
		{name: "lord howe gap", zone: "Australia/Lord_Howe", local: "2024-10-06T02:15:00", status: StatusNonexistent},
		{name: "apia skipped day", zone: "Pacific/Apia", local: "2011-12-30T12:00:00", status: StatusNonexistent},
		{name: "utc", zone: "UTC", local: "2024-10-27T02:30:00", status: StatusResolved, instant: "2024-10-27T02:30:00Z", offsetMins: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			local, err := time.Parse("2006-01-02T15:04:05", test.local)
			if err != nil {
				t.Fatal(err)
			}
			result, err := resolver.Resolve(test.zone, local)
			if err != nil || result.Status != test.status || result.OffsetMinutes != test.offsetMins {
				t.Fatalf("Resolve() = %+v, %v", result, err)
			}
			if test.instant != "" && result.Instant.Format(time.RFC3339) != test.instant {
				t.Fatalf("instant = %s, want %s", result.Instant.Format(time.RFC3339), test.instant)
			}
		})
	}
}

func TestPureResolverRejectsAliasesTraversalAndOutOfRangeTime(t *testing.T) {
	t.Parallel()
	resolver := testResolver(t, "Europe/Warsaw", "UTC")
	local := time.Date(2024, time.January, 1, 12, 0, 0, 0, time.UTC)
	for _, zone := range []string{"Poland", "../Europe/Warsaw", "Europe//Warsaw", " Europe/Warsaw", ""} {
		if _, err := resolver.Resolve(zone, local); !errors.Is(err, ErrInvalidZone) {
			t.Errorf("Resolve(%q) error = %v, want ErrInvalidZone", zone, err)
		}
	}
	if _, err := resolver.Resolve("UTC", time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, ErrInvalidWallTime) {
		t.Fatalf("out-of-range wall time error = %v", err)
	}
}

func TestPureResolverRejectsInvalidTZifAndTzdataDriftIsClosed(t *testing.T) {
	t.Parallel()
	if _, err := NewPureResolver("2025a", map[string][]byte{"UTC": []byte("not-tzif")}); !errors.Is(err, ErrTZDataUnavailable) {
		t.Fatalf("NewPureResolver invalid TZif error = %v", err)
	}
	resolver := testResolver(t, "UTC")
	if resolver.TZDataVersion() != "test-2026a" {
		t.Fatalf("TZDataVersion() = %q", resolver.TZDataVersion())
	}
	if err := RequireTZDataVersion(resolver, "test-2026b"); !errors.Is(err, ErrTZDataDrift) {
		t.Fatalf("RequireTZDataVersion drift error = %v", err)
	}
	if err := RequireTZDataVersion(resolver, "test-2026a"); err != nil {
		t.Fatalf("RequireTZDataVersion exact error = %v", err)
	}
}

func TestPureResolverCanonicalZonesAreSortedAndDefensive(t *testing.T) {
	t.Parallel()
	resolver := testResolver(t, "Europe/Warsaw", "UTC", "Australia/Lord_Howe")
	zones := resolver.CanonicalZones()
	if got, want := strings.Join(zones, ","), "Australia/Lord_Howe,Europe/Warsaw,UTC"; got != want {
		t.Fatalf("CanonicalZones() = %q, want %q", got, want)
	}
	zones[0] = "mutated"
	if resolver.CanonicalZones()[0] == "mutated" {
		t.Fatal("CanonicalZones() leaked mutable resolver storage")
	}
}

func TestReprocessPayloadIsExactAndValueFree(t *testing.T) {
	t.Parallel()
	valid := `{"run_id":"00000000-0000-4000-8000-000000000001","library_id":"00000000-0000-4000-8000-000000000002","policy_revision_id":"00000000-0000-4000-8000-000000000003"}`
	payload, err := decodeReprocessPayload([]byte(valid))
	if err != nil || payload.RunID == "" {
		t.Fatalf("decodeReprocessPayload() = %+v, %v", payload, err)
	}
	for _, invalid := range []string{
		`{}`, `[]`, `{"run_id":"x","library_id":"x","policy_revision_id":"x"}`,
		`{"run_id":"00000000-0000-4000-8000-000000000001","library_id":"00000000-0000-4000-8000-000000000002","policy_revision_id":"00000000-0000-4000-8000-000000000003","extra":true}`,
		valid + ` trailing`,
	} {
		if _, err := decodeReprocessPayload([]byte(invalid)); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("decodeReprocessPayload(%q) error = %v", invalid, err)
		}
	}
}

func testResolver(t *testing.T, names ...string) *PureResolver {
	t.Helper()
	data := make(map[string][]byte, len(names))
	for _, name := range names {
		bytes, err := os.ReadFile(filepath.Join(systemZoneinfoRoot, name))
		if err != nil {
			t.Skipf("system TZif fixture unavailable: %v", err)
		}
		data[name] = bytes
	}
	resolver, err := NewPureResolver("test-2026a", data)
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}
