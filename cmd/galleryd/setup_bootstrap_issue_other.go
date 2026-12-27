//go:build !linux

package main

import (
	"context"
	"io"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type unsupportedSetupBootstrapIssueRunner struct{}

func newSetupBootstrapIssueRunner() setupBootstrapIssueRunner {
	return unsupportedSetupBootstrapIssueRunner{}
}

func (unsupportedSetupBootstrapIssueRunner) IssueBootstrapProof(
	context.Context,
	setup.InstallationDocument,
	*os.File,
	*os.File,
) (setupapply.BootstrapProofIssueResult, error) {
	return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
}

func (unsupportedSetupBootstrapIssueRunner) RotateBootstrapProof(
	context.Context,
	setup.InstallationDocument,
	*os.File,
	*os.File,
) (setupapply.BootstrapProofIssueResult, error) {
	return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
}

func (unsupportedSetupBootstrapIssueRunner) VerifyBootstrapProof(
	context.Context,
	setup.InstallationDocument,
	*os.File,
	*os.File,
) (setupapply.BootstrapProofVerificationResult, error) {
	return setupapply.BootstrapProofVerificationResult{}, errSetupBootstrapIssueUnavailable
}

func runSetupBootstrapIssuePlatform(_ []string, _ io.Writer, _ io.Writer) error {
	return errSetupBootstrapIssueUnavailable
}

func runSetupBootstrapRotatePlatform(_ []string, _ io.Writer, _ io.Writer) error {
	return errSetupBootstrapIssueUnavailable
}

func runSetupBootstrapVerifyPlatform(_ []string, _ io.Writer, _ io.Writer) error {
	return errSetupBootstrapIssueUnavailable
}

func writeSetupBootstrapIssueProof(int, []byte) error {
	return errSetupBootstrapIssueUnavailable
}

func readSetupBootstrapVerifyProof(int) ([]byte, error) {
	return nil, errSetupBootstrapIssueUnavailable
}
