package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

type embeddingDoctorReport struct {
	CheckedAt time.Time               `json:"checked_at"`
	Spaces    []providers.ProbeResult `json:"spaces"`
}

func (report embeddingDoctorReport) Healthy() bool {
	if len(report.Spaces) == 0 {
		return false
	}
	for _, result := range report.Spaces {
		if !result.Healthy {
			return false
		}
	}
	return true
}

func runEmbeddingDoctor(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd doctor embeddings", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonOutput := flags.Bool("json", false, "write the report as JSON")
	timeout := flags.Duration("timeout", 2*time.Minute, "overall provider and database probe timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected embeddings doctor argument %q", flags.Arg(0))
	}
	if *timeout < time.Second || *timeout > 10*time.Minute {
		return fmt.Errorf("--timeout must be between 1s and 10m")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	rootContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(rootContext, *timeout)
	defer cancel()
	dependencies, err := openEmbeddingDependencies(ctx, cfg, jobs.Options{})
	if err != nil {
		return err
	}
	defer dependencies.Close()
	results, err := dependencies.ai.CheckAll(ctx)
	if err != nil {
		return fmt.Errorf("check the AI providers: %w", err)
	}
	if len(results) == 0 {
		return errors.New("no AI provider is connected: an administrator can connect one in the settings")
	}
	report := embeddingDoctorReport{CheckedAt: time.Now().UTC(), Spaces: results}
	if *jsonOutput {
		if err := writeJSON(stdout, report); err != nil {
			return fmt.Errorf("write embeddings doctor JSON: %w", err)
		}
	} else {
		for _, result := range report.Spaces {
			status := "ok"
			if !result.Healthy {
				status = "failed"
			}
			if _, err := fmt.Fprintf(stdout, "Embedding provider %s (%s): %s, dimension %d, %.1f ms, code %s\n",
				result.ProviderKey, result.Kind, status, result.Dimension, result.LatencyMS, result.Code); err != nil {
				return err
			}
		}
	}
	if !report.Healthy() {
		return fmt.Errorf("embeddings doctor failed")
	}
	return nil
}
