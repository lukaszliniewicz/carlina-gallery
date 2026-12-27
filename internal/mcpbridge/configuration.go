package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxSelectionPreviewInputBytes = 128 << 10

var (
	errSelectionPreviewInputInvalid  = errors.New("selection preview input is invalid")
	errSelectionPreviewInputTooLarge = errors.New("selection preview input exceeds the configured limits")
)

type selectionPreviewToolInput struct {
	Definition  source.SelectionDefinition `json:"definition" jsonschema:"Source-selection definition to compile and preview"`
	SamplePaths []string                   `json:"sample_paths" jsonschema:"Caller-supplied root-relative paths to evaluate"`
}

// addConfigurationTools registers a bounded, local-only proposal. It neither
// reads the installation nor changes a source policy.
func addConfigurationTools(server *mcp.Server) {
	selectionSchema := mustConfigurationToolSchema[selectionPreviewToolInput]()
	selectionSchema.Properties["sample_paths"].MaxItems = jsonschema.Ptr(source.CurrentSelectionLimits().MaxPathSamples)
	selectionSchema.Properties["sample_paths"].Items.MaxLength = jsonschema.Ptr(4096)
	mcp.AddTool[selectionPreviewToolInput, map[string]any](server, &mcp.Tool{
		Name:        "gallery_configuration_preview_selection",
		Description: "Compile a source-selection definition and preview caller-supplied paths. It does not scan the library or apply the policy.",
		InputSchema: selectionSchema,
	}, previewSelectionTool)
}

func mustConfigurationToolSchema[In any]() *jsonschema.Schema {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic("invalid MCP configuration tool schema")
	}
	return schema
}

func previewSelectionTool(_ context.Context, _ *mcp.CallToolRequest, input selectionPreviewToolInput) (*mcp.CallToolResult, map[string]any, error) {
	encodedInput, err := json.Marshal(input)
	if err != nil || len(encodedInput) > maxSelectionPreviewInputBytes {
		return nil, nil, errSelectionPreviewInputTooLarge
	}
	if len(input.SamplePaths) > source.CurrentSelectionLimits().MaxPathSamples {
		return nil, nil, errSelectionPreviewInputTooLarge
	}
	compiled, err := source.CompileSelection(input.Definition)
	if err != nil {
		return nil, nil, errSelectionPreviewInputInvalid
	}
	decisions := make([]source.SelectionDecision, 0, len(input.SamplePaths))
	for _, path := range input.SamplePaths {
		decision, err := compiled.Decide(path)
		if err != nil {
			return nil, nil, errSelectionPreviewInputInvalid
		}
		decisions = append(decisions, decision)
	}
	return nil, map[string]any{
		"definition":        compiled.Definition(),
		"definition_digest": compiled.Digest(),
		"decisions":         decisions,
		"applied":           false,
	}, nil
}
