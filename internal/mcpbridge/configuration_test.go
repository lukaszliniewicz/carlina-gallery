package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestNewConfigurationServerInMemoryExposesOnlyProposals(t *testing.T) {
	if NewConfigurationServer(" \n") != nil {
		t.Fatal("configuration-only server accepted an invalid build version")
	}
	session := newInMemoryMCPToolSession(t, NewConfigurationServer("mcpbridge-configuration-test"))
	ctx := context.Background()
	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal("list configuration-only MCP tools")
	}
	want := map[string]bool{
		"gallery_configuration_preview_selection": false,
	}
	if len(listed.Tools) != len(want) {
		t.Fatalf("configuration-only tool count = %d, want %d", len(listed.Tools), len(want))
	}
	for _, tool := range listed.Tools {
		if _, ok := want[tool.Name]; !ok {
			t.Fatalf("configuration-only server exposed unexpected tool %q", tool.Name)
		}
		want[tool.Name] = true
	}
	for name, found := range want {
		if !found {
			t.Fatalf("configuration-only server omitted tool %q", name)
		}
	}
	for _, name := range []string{"gallery_analysis_context", "gallery_analysis_input"} {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil && (result == nil || !result.IsError) {
			t.Fatalf("configuration-only server exposed analysis tool %q", name)
		}
	}
	proposal, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "gallery_configuration_preview_selection",
		Arguments: map[string]any{
			"definition":   map[string]any{"name": "photos", "default_action": "include", "case_mode": "sensitive", "rules": []any{}},
			"sample_paths": []any{"/photos/photo.jpg"},
		},
	})
	if err != nil || proposal.IsError {
		t.Fatal("configuration-only server could not validate a local proposal")
	}
	if output := structuredToolOutput(t, proposal); output["applied"] != false {
		t.Fatal("configuration-only proposal claimed to change active configuration")
	}
}

func TestConfigurationServerStdioHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.Command(os.Args[0], "-test.run=^TestMCPProcessHelper$")
	command.Env = append(os.Environ(), helperEnvironment+"=1", configurationOnlyEnvironment+"=1")
	client := mcp.NewClient(&mcp.Implementation{Name: "mcpbridge-configuration-test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatal("configuration-only MCP stdio handshake failed")
	}
	defer session.Close()
	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || len(listed.Tools) != 1 {
		t.Fatalf("configuration-only stdio catalogue = %d tools, err=%v", len(listed.Tools), err)
	}
}

func TestConfigurationToolsInMemoryCatalogueAndLocalProposals(t *testing.T) {
	session, requestCount := newConfigurationToolSession(t)
	ctx := context.Background()
	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal("list MCP tools")
	}
	if len(listed.Tools) != 14 {
		t.Fatalf("tool count = %d, want 14", len(listed.Tools))
	}
	selectionTool := findTool(t, listed.Tools, "gallery_configuration_preview_selection")
	selectionSchema := toolInputSchema(t, selectionTool)
	selectionProperties := selectionSchema["properties"].(map[string]any)
	samplePathsSchema := selectionProperties["sample_paths"].(map[string]any)
	arrayTypeAllowed := samplePathsSchema["type"] == "array"
	if types, ok := samplePathsSchema["type"].([]any); ok {
		for _, schemaType := range types {
			if schemaType == "array" {
				arrayTypeAllowed = true
				break
			}
		}
	}
	if !arrayTypeAllowed || samplePathsSchema["maxItems"] != float64(source.CurrentSelectionLimits().MaxPathSamples) {
		t.Fatalf("selection preview schema = %#v, want an array case with maxItems %d",
			samplePathsSchema, source.CurrentSelectionLimits().MaxPathSamples)
	}

	selectionResult, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: selectionTool.Name,
		Arguments: map[string]any{
			"definition": map[string]any{
				"name": "photos", "default_action": "exclude", "case_mode": "sensitive",
				"rules": []any{
					map[string]any{"action": " INCLUDE ", "matcher": " PREFIX ", "pattern": "/photos"},
					map[string]any{"action": "exclude", "matcher": "exact", "pattern": "/photos/private.jpg"},
				},
			},
			"sample_paths": []any{"/elsewhere/photo.jpg", "/photos/photo.jpg", "/photos/private.jpg"},
		},
	})
	if err != nil || selectionResult.IsError {
		t.Fatal("valid source-selection preview was rejected")
	}
	selectionOutput := structuredToolOutput(t, selectionResult)
	if selectionOutput["applied"] != false {
		t.Fatal("source-selection preview claimed to apply the definition")
	}
	if digest, ok := selectionOutput["definition_digest"].(string); !ok || len(digest) != 64 {
		t.Fatal("source-selection preview omitted its semantic digest")
	}
	definition, ok := selectionOutput["definition"].(map[string]any)
	if !ok || definition["default_action"] != string(source.SelectionExclude) || definition["case_mode"] != string(source.SelectionCaseSensitive) {
		t.Fatal("source-selection preview did not return the normalized definition")
	}
	rules, ok := definition["rules"].([]any)
	if !ok || len(rules) != 2 {
		t.Fatal("source-selection preview omitted the normalized rules")
	}
	firstRule, ok := rules[0].(map[string]any)
	if !ok || firstRule["action"] != string(source.SelectionInclude) || firstRule["matcher"] != string(source.SelectionMatchPrefix) {
		t.Fatal("source-selection preview did not canonicalize rule action and matcher")
	}
	decisions, ok := selectionOutput["decisions"].([]any)
	if !ok || len(decisions) != 3 {
		t.Fatal("source-selection preview returned the wrong decision count")
	}
	firstDecision, ok := decisions[0].(map[string]any)
	if !ok || firstDecision["path"] != "/elsewhere/photo.jpg" || firstDecision["included"] != false || firstDecision["winning_rule"] != nil {
		t.Fatal("source-selection preview did not explain its default decision")
	}
	middleDecision, ok := decisions[1].(map[string]any)
	if !ok || middleDecision["included"] != true {
		t.Fatal("source-selection preview did not apply the matching prefix rule")
	}
	middleWinner, ok := middleDecision["winning_rule"].(map[string]any)
	if !ok || fmt.Sprint(middleWinner["ordinal"]) != "0" || middleWinner["matcher"] != string(source.SelectionMatchPrefix) {
		t.Fatal("source-selection preview omitted the prefix-rule explanation")
	}
	lastDecision, ok := decisions[2].(map[string]any)
	if !ok || lastDecision["included"] != false {
		t.Fatal("source-selection preview did not apply the last matching rule")
	}
	winner, ok := lastDecision["winning_rule"].(map[string]any)
	if !ok || fmt.Sprint(winner["ordinal"]) != "1" || winner["matcher"] != string(source.SelectionMatchExact) ||
		winner["pattern"] != "/photos/private.jpg" {
		t.Fatal("source-selection preview omitted the winning-rule explanation")
	}
	assertNoToolSecret(t, selectionResult, testToken)
	if got := requestCount.Load(); got != 0 {
		t.Fatalf("local configuration tools made %d HTTP mock requests", got)
	}
}

func TestConfigurationToolsRejectInvalidAndOversizedInputsWithoutEcho(t *testing.T) {
	session, requestCount := newConfigurationToolSession(t)
	ctx := context.Background()
	selectionName := "gallery_configuration_preview_selection"

	invalidPathResult, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: selectionName,
		Arguments: map[string]any{
			"definition": map[string]any{
				"name": "photos", "default_action": "exclude", "case_mode": "sensitive", "rules": []any{},
			},
			"sample_paths": []any{"/photos/valid.jpg", "/photos/../invalid-path-marker.jpg"},
		},
	})
	assertConfigurationToolRejected(t, invalidPathResult, err, "invalid-path-marker", testToken)
	if invalidPathResult != nil && invalidPathResult.IsError && !toolResultContains(invalidPathResult, errSelectionPreviewInputInvalid.Error()) {
		t.Fatal("invalid selection sample did not return a closed validation error")
	}

	tooManyRules := make([]any, source.CurrentSelectionLimits().MaxRules+1)
	for index := range tooManyRules {
		tooManyRules[index] = map[string]any{"action": "include", "matcher": "exact", "pattern": "/photos/photo.jpg"}
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: selectionName,
		Arguments: map[string]any{
			"definition": map[string]any{
				"name": "photos", "default_action": "exclude", "case_mode": "sensitive", "rules": tooManyRules,
			},
			"sample_paths": []any{"/photos/photo.jpg"},
		},
	})
	assertConfigurationToolRejected(t, result, err, testToken)
	if result != nil && result.IsError && !toolResultContains(result, errSelectionPreviewInputInvalid.Error()) {
		t.Fatal("over-limit rule definition did not use the shared compiler validation")
	}

	tooManyPaths := make([]any, source.CurrentSelectionLimits().MaxPathSamples+1)
	for index := range tooManyPaths {
		tooManyPaths[index] = "/photos/photo.jpg"
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: selectionName,
		Arguments: map[string]any{
			"definition": map[string]any{
				"name": "photos", "default_action": "exclude", "case_mode": "sensitive", "rules": []any{},
			},
			"sample_paths": tooManyPaths,
		},
	})
	assertConfigurationToolRejected(t, result, err, testToken)

	largePaths := make([]any, 128)
	for index := range largePaths {
		largePaths[index] = "/" + strings.Repeat("a", 1100)
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: selectionName,
		Arguments: map[string]any{
			"definition": map[string]any{
				"name": "photos", "default_action": "exclude", "case_mode": "sensitive", "rules": []any{},
			},
			"sample_paths": largePaths,
		},
	})
	assertConfigurationToolRejected(t, result, err, testToken)
	if result != nil && result.IsError && !toolResultContains(result, errSelectionPreviewInputTooLarge.Error()) {
		t.Fatal("oversized selection preview did not return a closed size error")
	}
	if got := requestCount.Load(); got != 0 {
		t.Fatalf("rejected local configuration tools made %d HTTP mock requests", got)
	}
}

func newConfigurationToolSession(t *testing.T) (*mcp.ClientSession, *atomic.Int64) {
	t.Helper()
	var requestCount atomic.Int64
	mockHTTP := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requestCount.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(mockHTTP.Close)
	client, err := NewClient(testConnection(mockHTTP.URL))
	if err != nil {
		t.Fatal("create MCP bridge test client")
	}
	server, err := NewServer(client, "mcpbridge-configuration-test")
	if err != nil {
		t.Fatal("create MCP bridge test server")
	}
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal("connect in-memory MCP server")
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	toolClient := mcp.NewClient(&mcp.Implementation{Name: "mcpbridge-configuration-test-client", Version: "1"}, nil)
	session, err := toolClient.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal("connect in-memory MCP client")
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, &requestCount
}

func newInMemoryMCPToolSession(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	if server == nil {
		t.Fatal("MCP server was not constructed")
	}
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal("connect in-memory MCP server")
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	toolClient := mcp.NewClient(&mcp.Implementation{Name: "mcpbridge-configuration-test-client", Version: "1"}, nil)
	session, err := toolClient.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal("connect in-memory MCP client")
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func toolInputSchema(t *testing.T, tool *mcp.Tool) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal("marshal MCP input schema")
	}
	var schema map[string]any
	if err := json.Unmarshal(encoded, &schema); err != nil {
		t.Fatal("decode MCP input schema")
	}
	return schema
}

func structuredToolOutput(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	output, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatal("configuration tool did not return structured output")
	}
	return output
}

func assertConfigurationToolRejected(t *testing.T, result *mcp.CallToolResult, err error, sensitive ...string) {
	t.Helper()
	if err == nil && (result == nil || !result.IsError) {
		t.Fatal("configuration tool accepted an invalid input")
	}
	var response []byte
	if result != nil {
		if result.StructuredContent != nil {
			t.Fatal("configuration tool returned structured output for a rejected input")
		}
		response, _ = json.Marshal(result)
	}
	if err != nil {
		response = append(response, []byte(err.Error())...)
	}
	for _, value := range sensitive {
		if value != "" && strings.Contains(string(response), value) {
			t.Fatalf("configuration tool rejection echoed sensitive input %q", value)
		}
	}
}

func toolResultContains(result *mcp.CallToolResult, value string) bool {
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok && strings.Contains(text.Text, value) {
			return true
		}
	}
	return false
}

func assertNoToolSecret(t *testing.T, result *mcp.CallToolResult, secret string) {
	t.Helper()
	encoded, err := json.Marshal(result)
	if err != nil || strings.Contains(string(encoded), secret) {
		t.Fatal("configuration tool output exposed a credential")
	}
}
