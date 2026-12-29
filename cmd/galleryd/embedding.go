package main

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
)

// embeddingDependencies is what the embedding worker and its doctor share.
type embeddingDependencies struct {
	pool   *pgxpool.Pool
	search *search.Repository
	ai     *aisettings.Service
}

func (dependencies *embeddingDependencies) Close() { dependencies.pool.Close() }

func openEmbeddingDependencies(ctx context.Context, cfg config.Config) (*embeddingDependencies, error) {
	pool, err := database.Open(ctx, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: 0,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return nil, err
	}
	dependencies := &embeddingDependencies{pool: pool}
	if err := dependencies.prepare(ctx, cfg); err != nil {
		pool.Close()
		return nil, err
	}
	return dependencies, nil
}

func (dependencies *embeddingDependencies) prepare(ctx context.Context, cfg config.Config) error {
	if err := database.RequireCurrent(ctx, dependencies.pool); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.CredentialKeyFile) == "" {
		return errors.New("the encryption key file is required for AI providers")
	}
	cipher, err := encryptionkey.Load(ctx, dependencies.pool, cfg.CredentialKeyFile)
	if err != nil {
		return err
	}
	queue, err := jobs.New(dependencies.pool, jobs.Options{})
	if err != nil {
		return err
	}
	if dependencies.search, err = search.NewRepository(dependencies.pool, queue); err != nil {
		return err
	}
	dependencies.ai = aisettings.New(dependencies.pool, cipher, dependencies.search, searchmodel.New(cfg.ModelDirectory, 1))
	return nil
}
