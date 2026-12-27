package mcpbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	helperEnvironment            = "CARLINA_MCPBRIDGE_TEST_HELPER"
	endpointEnvironment          = "CARLINA_MCPBRIDGE_TEST_ENDPOINT"
	cancelEnvironment            = "CARLINA_MCPBRIDGE_TEST_CANCEL_AFTER"
	configurationOnlyEnvironment = "CARLINA_MCPBRIDGE_TEST_CONFIGURATION_ONLY"
)

func TestMCPProcessHelper(t *testing.T) {
	if os.Getenv(helperEnvironment) != "1" {
		return
	}
	ctx := context.Background()
	if durationText := os.Getenv(cancelEnvironment); durationText != "" {
		duration, err := time.ParseDuration(durationText)
		if err != nil || duration <= 0 {
			os.Exit(2)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		go func() {
			time.Sleep(duration)
			cancel()
		}()
	}
	var err error
	if os.Getenv(configurationOnlyEnvironment) == "1" {
		err = ServeConfiguration(ctx, "mcpbridge-test")
	} else {
		err = Serve(ctx, testConnection(os.Getenv(endpointEnvironment)), "mcpbridge-test")
	}
	if err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestMCPStdioHandshakeToolsSchemaAndImage(t *testing.T) {
	fixture := tinyJPEG(t)
	hash := sha256.Sum256(fixture)
	sha := hex.EncodeToString(hash[:])
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.RawQuery != "" || request.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(writer, "invalid test request", http.StatusBadRequest)
			return
		}
		switch request.URL.Path {
		case "/api/v1/analysis/context":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"access_id":"` + testAccessID + `","library_id":"` + testLibraryID + `","max_run_items":1000}`))
		case "/api/v1/analysis/input":
			var input analysis.InputRequest
			if err := json.NewDecoder(request.Body).Decode(&input); err != nil || input.ItemID != testItemID || input.InputSHA256 != sha {
				http.Error(writer, "invalid synthetic input request", http.StatusBadRequest)
				return
			}
			writer.Header().Set("Content-Type", "image/jpeg")
			writer.Header().Set("X-Carlina-Input-SHA256", sha)
			writer.Header().Set("X-Carlina-Input-Width", "2")
			writer.Header().Set("X-Carlina-Input-Height", "3")
			writer.Header().Set("X-Carlina-Item-ID", testItemID)
			_, _ = writer.Write(fixture)
		default:
			http.Error(writer, "unexpected operation", http.StatusNotFound)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.Command(os.Args[0], "-test.run=^TestMCPProcessHelper$")
	command.Env = append(os.Environ(), helperEnvironment+"=1", endpointEnvironment+"="+server.URL)
	client := mcp.NewClient(&mcp.Implementation{Name: "mcpbridge-test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatal("MCP stdio handshake failed")
	}
	defer session.Close()

	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal("MCP tool listing failed")
	}
	want := map[string]bool{
		"gallery_analysis_context": false, "gallery_analysis_assets": false,
		"gallery_analysis_create_run": false, "gallery_analysis_get_run": false,
		"gallery_analysis_manifest": false, "gallery_analysis_claim": false,
		"gallery_analysis_renew": false, "gallery_analysis_release": false,
		"gallery_analysis_input": false, "gallery_analysis_submit": false,
		"gallery_analysis_results": false, "gallery_analysis_search": false,
		"gallery_analysis_cancel":                          false,
		"gallery_configuration_validate_embedding_profile": false,
		"gallery_configuration_preview_selection":          false,
	}
	for _, tool := range listed.Tools {
		if _, ok := want[tool.Name]; !ok {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		want[tool.Name] = true
	}
	for name, found := range want {
		if !found {
			t.Fatalf("missing tool %q", name)
		}
	}
	if len(listed.Tools) != len(want) {
		t.Fatal("tool list does not contain exactly fifteen tools")
	}
	if resources, err := session.ListResources(ctx, &mcp.ListResourcesParams{}); err != nil || len(resources.Resources) != 0 {
		t.Fatal("first version unexpectedly registered MCP resources")
	}

	submit := findTool(t, listed.Tools, "gallery_analysis_submit")
	schemaBytes, err := json.Marshal(submit.InputSchema)
	if err != nil {
		t.Fatal("serialize submit tool schema")
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal("decode submit tool schema")
	}
	properties := schema["properties"].(map[string]any)
	items := properties["items"].(map[string]any)
	itemSchema := items["items"].(map[string]any)
	itemProperties := itemSchema["properties"].(map[string]any)
	components := itemProperties["components"].(map[string]any)
	if components["type"] != "object" || components["format"] == "byte" || components["contentEncoding"] == "base64" {
		t.Fatal("submit components schema does not describe a nested JSON object")
	}

	contextResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "gallery_analysis_context", Arguments: map[string]any{}})
	if err != nil || contextResult.IsError {
		t.Fatal("context tool call failed")
	}
	structured, ok := contextResult.StructuredContent.(map[string]any)
	if !ok || structured["access_id"] != testAccessID {
		t.Fatal("context tool did not return the structured DTO object")
	}
	for _, block := range contextResult.Content {
		if text, ok := block.(*mcp.TextContent); ok && strings.Contains(text.Text, testToken) {
			t.Fatal("tool output exposed the connection token")
		}
	}
	encodedContext, err := json.Marshal(contextResult)
	if err != nil || strings.Contains(string(encodedContext), testToken) {
		t.Fatal("structured context output exposed the connection token")
	}

	imageResult, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "gallery_analysis_input",
		Arguments: map[string]any{
			"run_id": testRunID, "batch_id": testBatchID, "item_id": testItemID,
			"lease_token": "synthetic-lease", "input_sha256": sha,
		},
	})
	if err != nil || imageResult.IsError || len(imageResult.Content) != 2 {
		t.Fatal("image tool call did not return metadata and image content")
	}
	metadataText, ok := imageResult.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatal("image tool metadata is not text JSON")
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataText.Text), &metadata); err != nil || metadata["item_id"] != testItemID {
		t.Fatal("image tool metadata is not the expected JSON object")
	}
	imageContent, ok := imageResult.Content[1].(*mcp.ImageContent)
	if !ok || imageContent.MIMEType != "image/jpeg" || string(imageContent.Data) != string(fixture) {
		t.Fatal("image tool did not return native JPEG content")
	}
}

func TestServeEOFAndContextCancellationExitCleanly(t *testing.T) {
	for _, test := range []struct {
		name              string
		cancelAfter       string
		closeInput        bool
		configurationOnly bool
	}{
		{name: "stdin EOF", closeInput: true},
		{name: "context cancellation", cancelAfter: "100ms"},
		{name: "configuration-only stdin EOF", closeInput: true, configurationOnly: true},
		{name: "configuration-only context cancellation", cancelAfter: "100ms", configurationOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.Command(os.Args[0], "-test.run=^TestMCPProcessHelper$")
			command.Env = append(os.Environ(), helperEnvironment+"=1", endpointEnvironment+"=https://gallery.example")
			if test.configurationOnly {
				command.Env = append(command.Env, configurationOnlyEnvironment+"=1")
			}
			if test.cancelAfter != "" {
				command.Env = append(command.Env, cancelEnvironment+"="+test.cancelAfter)
			}
			command.Stdout = io.Discard
			command.Stderr = io.Discard
			stdin, err := command.StdinPipe()
			if err != nil {
				t.Fatal("create helper stdin")
			}
			if err := command.Start(); err != nil {
				t.Fatal("start helper process")
			}
			if test.closeInput {
				if err := stdin.Close(); err != nil {
					t.Fatal("close helper stdin")
				}
			} else {
				defer stdin.Close()
			}
			done := make(chan error, 1)
			go func() { done <- command.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal("Serve did not exit cleanly")
				}
			case <-time.After(5 * time.Second):
				_ = command.Process.Kill()
				<-done
				t.Fatal("Serve did not stop after EOF or cancellation")
			}
		})
	}
}

func findTool(t *testing.T, tools []*mcp.Tool, name string) *mcp.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}
