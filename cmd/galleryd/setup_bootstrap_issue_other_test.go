//go:build !linux

package main

import (
	"bytes"
	"errors"
	"testing"
)

func TestSetupBootstrapIssueFailsClosedOutsideLinux(t *testing.T) {
	if err := runSetupBootstrapIssue(nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errSetupBootstrapIssueUnavailable) {
		t.Fatalf("runSetupBootstrapIssue() error = %v, want unavailable", err)
	}
	if err := runSetupBootstrapVerify(nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errSetupBootstrapIssueUnavailable) {
		t.Fatalf("runSetupBootstrapVerify() error = %v, want unavailable", err)
	}
}
