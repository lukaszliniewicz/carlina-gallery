package main

import (
	"context"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

func TestWorkerObservabilityDisabledPreservesContext(t *testing.T) {
	ctx := context.Background()
	actual, closeServer, err := startWorkerObservability(ctx, config.Config{}, "source", "")
	if err != nil || actual != ctx || observability.FromContext(actual) != nil {
		t.Fatal("disabled observability changed worker context")
	}
	closeServer()
}

func TestWorkerObservabilityOverrideIsValidatedBeforeProfiling(t *testing.T) {
	t.Setenv("CARLINA_OBSERVABILITY_ADDRESS", "")
	t.Setenv("CARLINA_OBSERVABILITY_PROFILING", "true")
	cfg, err := loadWorkerConfiguration("127.0.0.1:9401")
	if err != nil || cfg.ObservabilityAddress != "127.0.0.1:9401" || !cfg.ObservabilityProfiling {
		t.Fatalf("valid worker override rejected: %v", err)
	}
	if _, err := loadWorkerConfiguration("untrusted.invalid:9401"); err == nil {
		t.Fatal("nonliteral worker listener accepted")
	}
}
