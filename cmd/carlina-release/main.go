// carlina-release builds a local signed, unpacked release bundle. It has no
// public setup, download, activation, or production-trust-key behavior.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasepack"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runContext(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "carlina-release: release package failed")
		os.Exit(1)
	}
}

func run(arguments []string, stdout, stderr io.Writer) error {
	return runContext(context.Background(), arguments, stdout, stderr)
}

func runContext(ctx context.Context, arguments []string, stdout, stderr io.Writer) error {
	if len(arguments) != 0 && arguments[0] == "package" {
		arguments = arguments[1:]
	}
	flags := flag.NewFlagSet("carlina-release", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repository := flags.String("repo", "", "absolute repository root (defaults to current directory)")
	version := flags.String("version", "", "bounded project semantic version")
	schemaMin := flags.String("schema-min", "", "minimum supported database schema")
	schemaMax := flags.String("schema-max", "", "maximum supported database schema")
	keyID := flags.String("key-id", "", "release signing key identifier")
	keyFile := flags.String("key-file", "", "absolute protected raw Ed25519 private-key file")
	output := flags.String("output", "", "absolute fresh unpacked bundle directory")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: carlina-release package --version VERSION --schema-min N --schema-max N --key-id ID --key-file ABSOLUTE_PATH --output ABSOLUTE_PATH [--repo ABSOLUTE_PATH]")
	}
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return releasepack.ErrInvalidInput
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return releasepack.ErrInvalidInput
	}
	if *repository == "" {
		absolute, err := filepath.Abs(workingDirectory)
		if err != nil {
			return releasepack.ErrInvalidInput
		}
		*repository = filepath.Clean(absolute)
	}
	for _, target := range []*string{repository, keyFile, output} {
		if *target == "" || !filepath.IsAbs(*target) || filepath.Clean(*target) != *target {
			return releasepack.ErrInvalidInput
		}
	}
	minimum, err := parseSchema(*schemaMin)
	if err != nil {
		return releasepack.ErrInvalidInput
	}
	maximum, err := parseSchema(*schemaMax)
	if err != nil {
		return releasepack.ErrInvalidInput
	}
	result, err := releasepack.BuildPackage(ctx, releasepack.ExecRunner{}, releasepack.BuildRequest{
		Repository: *repository, Version: *version, SchemaMin: minimum, SchemaMax: maximum, KeyID: *keyID, KeyFile: *keyFile, Output: *output,
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, releasepack.FormatResult(result))
	return err
}

func parseSchema(value string) (uint32, error) {
	if value == "" {
		return 0, errors.New("missing schema")
	}
	parsed, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, err
	}
	return uint32(parsed), nil
}
