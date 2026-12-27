package config

import "testing"

func TestSourceInputBudgetCoversEveryAdmittedOriginal(t *testing.T) {
	t.Parallel()
	for _, values := range []map[string]string{nil, {"CARLINA_SOURCE_ORIGINAL_MAX_BYTES": "8589934592"}} {
		cfg, err := LoadWithLookup(mapLookup(values))
		if err != nil || cfg.SourceInputBudgetBytes < cfg.SourceOriginalMaxBytes ||
			cfg.SourceInputObjectLimit != 16 || cfg.SourceInputIdleSeconds != 30 {
			t.Fatalf("finite default input admission is inconsistent: %v", err)
		}
	}
	for _, values := range []map[string]string{
		{"CARLINA_SOURCE_INPUT_BUDGET_BYTES": "0"},
		{"CARLINA_SOURCE_INPUT_BUDGET_BYTES": "1073741824"},
		{"CARLINA_SOURCE_INPUT_BUDGET_BYTES": "1099511627777"},
		{"CARLINA_SOURCE_INPUT_OBJECT_LIMIT": "0"},
		{"CARLINA_SOURCE_INPUT_OBJECT_LIMIT": "257"},
		{"CARLINA_SOURCE_INPUT_IDLE_SECONDS": "0"},
		{"CARLINA_SOURCE_INPUT_IDLE_SECONDS": "601"},
	} {
		if _, err := LoadWithLookup(mapLookup(values)); err == nil {
			t.Fatalf("accepted impossible or unbounded source input configuration: %v", values)
		}
	}
}
