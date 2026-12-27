package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxStdioLineLength = 2 << 20

var (
	errServerConfiguration = errors.New("MCP server configuration is invalid")
	errStdioTransport      = errors.New("MCP stdio transport failed")
)

// NewServer registers the current analysis and local configuration proposal tools.
func NewServer(client *Client, buildVersion string) (*mcp.Server, error) {
	if client == nil {
		return nil, errInvalidConnection
	}
	server, err := newQuietMCPServer("carlina-gallery-analysis", buildVersion)
	if err != nil {
		return nil, err
	}

	addJSONTool[struct{}](server, client, "context", "Inspect scoped access and limits.", "context")
	addJSONTool[analysis.AssetListInput](server, client, "assets", "List authorized photos by opaque identity. A run may contain photos whose input is not ready.", "assets")
	addJSONTool[analysis.CreateRunInput](server, client, "create_run", "Create a bounded passive run. Missing pictures are made for it.", "create_run")
	addJSONTool[analysis.RunCommand](server, client, "get_run", "Inspect run progress.", "get_run")
	addJSONTool[analysis.RunCommand](server, client, "manifest", "Fetch the exact shared instructions and schema.", "manifest")
	addJSONTool[analysis.ClaimInput](server, client, "claim", "Claim a bounded batch with a replay key. An empty batch with the reason waiting means that other photos are in progress or their pictures are still being made.", "claim")
	addJSONTool[analysis.BatchInput](server, client, "renew", "Extend the exact claim.", "renew")
	addJSONTool[analysis.BatchInput](server, client, "release", "Return the exact claim.", "release")
	addImageTool(server, client)
	addSubmitTool(server, client)
	addJSONTool[analysis.ResultsInput](server, client, "results", "Read current authorized results.", "results")
	addJSONTool[analysis.SearchInput](server, client, "search", "Search published effective text.", "search")
	addJSONTool[analysis.RunCommand](server, client, "cancel", "Cancel and fence the run.", "cancel")
	addConfigurationTools(server)
	return server, nil
}

func newQuietMCPServer(name, buildVersion string) (*mcp.Server, error) {
	if strings.TrimSpace(buildVersion) == "" || len(buildVersion) > 128 || strings.ContainsAny(buildVersion, "\r\n\x00") {
		return nil, errServerConfiguration
	}
	return mcp.NewServer(
		&mcp.Implementation{Name: name, Version: buildVersion},
		&mcp.ServerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
	), nil
}

// Serve runs the MCP protocol on stdin/stdout. Only protocol messages are
// written to stdout; all transport diagnostics are replaced with a closed error.
func Serve(ctx context.Context, connection Connection, buildVersion string) error {
	if ctx == nil {
		return errInvalidRequest
	}
	client, err := NewClient(connection)
	if err != nil {
		return errInvalidConnection
	}
	defer client.http.CloseIdleConnections()
	server, err := NewServer(client, buildVersion)
	if err != nil {
		return err
	}
	return serveStdio(ctx, server)
}

func serveStdio(ctx context.Context, server *mcp.Server) error {
	err := server.Run(ctx, &mcp.StdioTransport{MaxLineLength: maxStdioLineLength})
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return nil
	}
	return errStdioTransport
}

func addJSONTool[In any](server *mcp.Server, client *Client, name, description, operation string) {
	mcp.AddTool[In, map[string]any](server, &mcp.Tool{
		Name:        "gallery_analysis_" + name,
		Description: description,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, map[string]any, error) {
		var output map[string]any
		if err := client.Call(ctx, operation, input, &output); err != nil {
			return nil, nil, err
		}
		return nil, output, nil
	})
}

type submitToolInput struct {
	RunID      string           `json:"run_id"`
	BatchID    string           `json:"batch_id"`
	BatchToken string           `json:"batch_token"`
	RequestKey string           `json:"request_key"`
	Items      []submitToolItem `json:"items"`
}

type submitToolItem struct {
	ItemID      string         `json:"item_id"`
	LeaseToken  string         `json:"lease_token"`
	InputSHA256 string         `json:"input_sha256"`
	Components  map[string]any `json:"components"`
}

func addSubmitTool(server *mcp.Server, client *Client) {
	mcp.AddTool[submitToolInput, map[string]any](server, &mcp.Tool{
		Name:        "gallery_analysis_submit",
		Description: "Validate and publish independent components.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input submitToolInput) (*mcp.CallToolResult, map[string]any, error) {
		domainInput, err := input.domain()
		if err != nil {
			return nil, nil, errInvalidRequest
		}
		var output map[string]any
		if err := client.Call(ctx, "submit", domainInput, &output); err != nil {
			return nil, nil, err
		}
		return nil, output, nil
	})
}

func (input submitToolInput) domain() (analysis.SubmitInput, error) {
	result := analysis.SubmitInput{
		RunID: input.RunID, BatchID: input.BatchID, BatchToken: input.BatchToken,
		RequestKey: input.RequestKey, Items: make([]analysis.ItemSubmission, 0, len(input.Items)),
	}
	for _, item := range input.Items {
		components := make(map[analysis.Component]json.RawMessage, len(item.Components))
		for name, value := range item.Components {
			encoded, err := json.Marshal(value)
			if err != nil {
				return analysis.SubmitInput{}, errInvalidRequest
			}
			components[analysis.Component(name)] = encoded
		}
		result.Items = append(result.Items, analysis.ItemSubmission{
			ItemID: item.ItemID, LeaseToken: item.LeaseToken,
			InputSHA256: item.InputSHA256, Components: components,
		})
	}
	return result, nil
}

func addImageTool(server *mcp.Server, client *Client) {
	mcp.AddTool[analysis.InputRequest, map[string]any](server, &mcp.Tool{
		Name:        "gallery_analysis_input",
		Description: "Fetch the exact current image for a claimed item.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input analysis.InputRequest) (*mcp.CallToolResult, map[string]any, error) {
		var output analysis.Image
		if err := client.Call(ctx, "input", input, &output); err != nil {
			return nil, nil, err
		}
		metadata := map[string]any{
			"item_id": output.ItemID,
			"sha256":  output.SHA256,
			"width":   output.Width,
			"height":  output.Height,
		}
		text, err := json.Marshal(metadata)
		if err != nil {
			return nil, nil, errInvalidResponse
		}
		result := &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: string(text)},
			&mcp.ImageContent{Data: output.Data, MIMEType: "image/jpeg"},
		}}
		return result, metadata, nil
	})
}
