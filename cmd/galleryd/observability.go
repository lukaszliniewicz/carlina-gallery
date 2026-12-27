package main

import (
	"context"
	"os"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

func loadWorkerConfiguration(addressOverride string) (config.Config, error) {
	if addressOverride == "" {
		return config.Load()
	}
	return config.LoadWithLookup(func(name string) (string, bool) {
		if name == "CARLINA_OBSERVABILITY_ADDRESS" {
			return addressOverride, true
		}
		return os.LookupEnv(name)
	})
}

func startWorkerObservability(ctx context.Context, cfg config.Config, role, addressOverride string) (context.Context, func(), error) {
	if addressOverride != "" {
		cfg.ObservabilityAddress = strings.TrimSpace(addressOverride)
		if err := cfg.Validate(); err != nil {
			return ctx, nil, err
		}
	}
	if cfg.ObservabilityAddress == "" {
		return ctx, func() {}, nil
	}
	registry, err := observability.New(role)
	if err != nil {
		return ctx, nil, err
	}
	shutdown, err := observability.StartServer(ctx, cfg.ObservabilityAddress, registry, cfg.ObservabilityProfiling)
	if err != nil {
		return ctx, nil, err
	}
	return observability.WithRegistry(ctx, registry), shutdown, nil
}
