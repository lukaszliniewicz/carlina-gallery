package mcpbridge

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewConfigurationServer registers exactly the local configuration proposal
// tools. It returns nil when the build version is invalid.
func NewConfigurationServer(buildVersion string) *mcp.Server {
	server, err := newQuietMCPServer("carlina-gallery-configuration", buildVersion)
	if err != nil {
		return nil
	}
	addConfigurationTools(server)
	return server
}

// ServeConfiguration runs the local proposal tools over bounded MCP stdio.
// This mode needs no Gallery connection, database, or installation settings.
func ServeConfiguration(ctx context.Context, buildVersion string) error {
	if ctx == nil {
		return errInvalidRequest
	}
	server := NewConfigurationServer(buildVersion)
	if server == nil {
		return errServerConfiguration
	}
	return serveStdio(ctx, server)
}
