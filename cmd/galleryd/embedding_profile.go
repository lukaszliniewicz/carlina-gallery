package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
)

// Preparing a profile is an explicit trust-on-first-observation operation. It
// uses public canaries only and never opens the Gallery database or registers
// the observed endpoint. Import, validation and activation remain separate.
func runPrepareEmbeddingProfile(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd settings prepare-embedding-profile", flag.ContinueOnError)
	flags.SetOutput(stderr)
	inputPath := flags.String("definition-file", "", "path-free model profile JSON template")
	outputPath := flags.String("output-file", "", "new profile file; existing files are never overwritten")
	keyPath := flags.String("api-key-file", "", "optional private bearer file; never included in the output")
	timeout := flags.Duration("timeout", 2*time.Minute, "total public-canary observation deadline")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errors.New("embedding profile command arguments are invalid")
	}
	if flags.NArg() != 0 || *inputPath == "" || *outputPath == "" || *timeout < time.Second || *timeout > 5*time.Minute {
		return errors.New("definition-file, output-file and a deadline between 1s and 5m are required")
	}
	if _, err := os.Lstat(*outputPath); err == nil || !os.IsNotExist(err) {
		return errors.New("choose a new embedding profile output file")
	}
	raw, err := readEmbeddingProfileFile(*inputPath, 64<<10, false)
	if err != nil {
		return fmt.Errorf("embedding profile definition could not be read: %w", err)
	}
	// Templates use zero fingerprints until the operator explicitly observes
	// their selected runtime. Normal decoding still rejects secret/path fields.
	profile, err := runtimeconfig.DecodeEmbeddingProfile(raw)
	if err != nil {
		return fmt.Errorf("embedding profile definition is invalid: %w", err)
	}
	var key []byte
	if *keyPath != "" {
		key, err = readEmbeddingProfileFile(*keyPath, 4096, true)
		if err != nil {
			return fmt.Errorf("embedding profile bearer file could not be read privately: %w", err)
		}
		defer clear(key)
	}
	encoded, err := json.Marshal(profile)
	if err != nil {
		return fmt.Errorf("embedding profile definition is invalid: %w", err)
	}
	var config providers.ProviderConfig
	if json.Unmarshal(encoded, &config) != nil {
		return errors.New("embedding profile definition is invalid")
	}
	ctx, stop := settingsSignalContext(*timeout)
	defer stop()
	observed, err := providers.ObserveAttestation(ctx, config, key)
	if err != nil {
		return err // The observer returns closed, payload-free errors only.
	}
	profile.Spaces[0] = observed
	profile, err = runtimeconfig.NormalizeEmbeddingProfile(profile)
	if err != nil {
		return fmt.Errorf("observed embedding profile is invalid: %w", err)
	}
	encoded, err = json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return fmt.Errorf("observed embedding profile could not be encoded: %w", err)
	}
	encoded = append(encoded, '\n')
	file, err := os.OpenFile(*outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("a new embedding profile output file could not be created: %w", err)
	}
	complete := false
	defer func() {
		_ = file.Close()
		if !complete {
			_ = os.Remove(*outputPath)
		}
	}()
	if _, err = file.Write(encoded); err != nil {
		return fmt.Errorf("embedding profile output could not be written: %w", err)
	}
	if err = file.Sync(); err != nil {
		return fmt.Errorf("embedding profile output could not be saved: %w", err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("embedding profile output could not be closed: %w", err)
	}
	complete = true
	_, err = fmt.Fprintln(stdout, "Prepared a model profile using public canaries. Verify the model and artifact identity, then import the profile in administrator provider settings. Nothing was registered or activated.")
	return err
}

func readEmbeddingProfileFile(path string, maximum int64, private bool) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() < 1 || before.Size() > maximum || (private && before.Mode().Perm()&0o077 != 0) {
		return nil, errors.New("invalid profile input")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("profile input unavailable: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) || !opened.Mode().IsRegular() || opened.Size() < 1 || opened.Size() > maximum || (private && opened.Mode().Perm()&0o077 != 0) {
		return nil, errors.New("profile input changed")
	}
	data, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil || len(data) == 0 || int64(len(data)) > maximum {
		clear(data)
		return nil, errors.New("profile input unreadable")
	}
	return data, nil
}
