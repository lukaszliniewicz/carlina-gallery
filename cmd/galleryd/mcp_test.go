package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mcpbridge"
)

const commandActor = "00000000-0000-4000-8000-000000000001"
const commandLibrary = "00000000-0000-4000-8000-000000000002"
const commandAccess = "00000000-0000-4000-8000-000000000003"
const commandToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

type mcpCommandStub struct {
	issued  analysis.IssuedAccess
	spec    analysis.AccessSpec
	revoked string
}

func (s *mcpCommandStub) IssueAccess(_ context.Context, actor string, spec analysis.AccessSpec) (analysis.IssuedAccess, error) {
	if actor != commandActor {
		return analysis.IssuedAccess{}, analysis.ErrAccessDenied
	}
	s.spec = spec
	return s.issued, nil
}
func (s *mcpCommandStub) RevokeAccess(_ context.Context, actor, id string) (analysis.AccessContext, error) {
	if actor != commandActor {
		return analysis.AccessContext{}, analysis.ErrAccessDenied
	}
	s.revoked = id
	return s.issued.Context, nil
}
func issueCommandArgs() []string {
	return []string{"issue", "--actor-user-id", commandActor, "--library-id", commandLibrary, "--destination", "test framework", "--approve-external-processing", "--allow-managed", "--endpoint", "http://127.0.0.1:8191", "--connection-file", "/private/test-connection.json"}
}
func TestMCPIssuePublishesOnlyPrivateCredentialAndRevokesOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "file-failure"}[fail], func(t *testing.T) {
			stub := &mcpCommandStub{issued: analysis.IssuedAccess{Token: commandToken, Context: analysis.AccessContext{AccessID: commandAccess, LibraryID: commandLibrary, ExpiresAt: time.Now().Add(time.Hour)}}}
			var saved mcpbridge.Connection
			closed := false
			deps := mcpCommandDependencies{open: func(context.Context) (mcpAccessCommands, func(), error) { return stub, func() { closed = true }, nil }, save: func(path string, c mcpbridge.Connection) error {
				saved = c
				if fail {
					return errors.New("private filesystem details")
				}
				return nil
			}}
			var out, stderr bytes.Buffer
			err := runMCPWithDependencies(issueCommandArgs(), buildinfo.Info{}, &out, &stderr, deps)
			if (err != nil) != fail || !closed || saved.Token != commandToken || !stub.spec.ApproveExternal {
				t.Fatalf("err=%v closed=%t", err, closed)
			}
			if fail && stub.revoked != commandAccess {
				t.Fatal("orphaned grant")
			}
			if !fail && stub.revoked != "" {
				t.Fatal("unexpected revocation")
			}
			visible := out.String() + stderr.String()
			if err != nil {
				visible += err.Error()
			}
			if strings.Contains(visible, commandToken) || strings.Contains(visible, "private filesystem details") {
				t.Fatal("credential or private error leaked")
			}
		})
	}
}
func TestMCPIssueRequiresExplicitApprovalBeforeDatabase(t *testing.T) {
	opened := false
	deps := mcpCommandDependencies{open: func(context.Context) (mcpAccessCommands, func(), error) {
		opened = true
		return nil, nil, errors.New("unexpected open")
	}}
	args := issueCommandArgs()
	without := []string{}
	for _, arg := range args {
		if arg != "--approve-external-processing" {
			without = append(without, arg)
		}
	}
	if err := runMCPWithDependencies(without, buildinfo.Info{}, &bytes.Buffer{}, &bytes.Buffer{}, deps); !errors.Is(err, analysis.ErrInvalidInput) || opened {
		t.Fatalf("err=%v opened=%t", err, opened)
	}
}
func TestMCPServeUsesNoDatabaseAndWritesNoProtocolNoise(t *testing.T) {
	called := false
	deps := mcpCommandDependencies{load: func(string) (mcpbridge.Connection, error) { return mcpbridge.Connection{Token: commandToken}, nil }, serve: func(_ context.Context, c mcpbridge.Connection, version string) error {
		called = c.Token == commandToken && version == "test-version"
		return nil
	}}
	var out, stderr bytes.Buffer
	if err := runMCPWithDependencies([]string{"serve", "--connection-file", "/private/connection.json"}, buildinfo.Info{Version: "test-version"}, &out, &stderr, deps); err != nil || !called || out.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("err=%v called=%t", err, called)
	}
}

func TestMCPConfigurationOnlySkipsConnectionAndDatabaseHelpers(t *testing.T) {
	helperCalls := 0
	servedVersion := ""
	deps := mcpCommandDependencies{
		open: func(context.Context) (mcpAccessCommands, func(), error) {
			helperCalls++
			return nil, nil, errors.New("unexpected database open")
		},
		load: func(string) (mcpbridge.Connection, error) {
			helperCalls++
			return mcpbridge.Connection{}, errors.New("unexpected connection load")
		},
		save: func(string, mcpbridge.Connection) error {
			helperCalls++
			return errors.New("unexpected connection save")
		},
		serve: func(context.Context, mcpbridge.Connection, string) error {
			helperCalls++
			return errors.New("unexpected analysis serve")
		},
		serveConfiguration: func(ctx context.Context, version string) error {
			if ctx == nil {
				t.Fatal("configuration-only service received a nil context")
			}
			servedVersion = version
			return nil
		},
	}
	var stdout, stderr bytes.Buffer
	err := runMCPWithDependencies([]string{"serve", "--configuration-only"},
		buildinfo.Info{Version: "test-version"}, &stdout, &stderr, deps)
	if err != nil || helperCalls != 0 || servedVersion != "test-version" || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("err=%v helperCalls=%d servedVersion=%q stdout=%q stderr=%q",
			err, helperCalls, servedVersion, stdout.String(), stderr.String())
	}
}

func TestMCPConfigurationOnlyFailsClosedBeforeHelpers(t *testing.T) {
	helperCalls := 0
	deps := mcpCommandDependencies{
		open: func(context.Context) (mcpAccessCommands, func(), error) {
			helperCalls++
			return nil, nil, errors.New("unexpected database open")
		},
		load: func(string) (mcpbridge.Connection, error) {
			helperCalls++
			return mcpbridge.Connection{}, errors.New("unexpected connection load")
		},
		save: func(string, mcpbridge.Connection) error {
			helperCalls++
			return errors.New("unexpected connection save")
		},
		serve: func(context.Context, mcpbridge.Connection, string) error {
			helperCalls++
			return errors.New("unexpected analysis serve")
		},
	}
	if err := runMCPWithDependencies([]string{"serve", "--configuration-only"},
		buildinfo.Info{Version: "test-version"}, &bytes.Buffer{}, &bytes.Buffer{}, deps); err == nil || helperCalls != 0 {
		t.Fatalf("nil configuration service err=%v helperCalls=%d", err, helperCalls)
	}

	deps.serveConfiguration = func(context.Context, string) error {
		helperCalls++
		return nil
	}
	for _, args := range [][]string{
		{"serve", "--configuration-only", "--connection-file", "/private/connection.json"},
		{"serve", "--connection-file", "/private/connection.json", "--configuration-only"},
		{"serve", "--configuration-only", "--connection-file="},
		{"serve", "--configuration-only", "positional"},
	} {
		if err := runMCPWithDependencies(args, buildinfo.Info{Version: "test-version"},
			&bytes.Buffer{}, &bytes.Buffer{}, deps); err == nil || helperCalls != 0 {
			t.Fatalf("invalid serve arguments %q err=%v helperCalls=%d", args, err, helperCalls)
		}
	}
}
