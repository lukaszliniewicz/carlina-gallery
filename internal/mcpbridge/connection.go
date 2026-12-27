// Package mcpbridge exposes the bounded analysis API through MCP stdio.
package mcpbridge

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
)

const (
	connectionVersion  = 1
	maxConnectionBytes = 16 << 10
)

var (
	errInvalidConnection = errors.New("MCP connection configuration is invalid")
	errConnectionFile    = errors.New("MCP connection file is unavailable or unsafe")
	errConnectionExpired = errors.New("MCP connection has expired")
)

// Connection is a private, owner-scoped API credential and its fixed endpoint.
// Do not include it in tool output or diagnostics.
type Connection struct {
	Version   int       `json:"version"`
	Endpoint  string    `json:"endpoint"`
	AccessID  string    `json:"access_id"`
	LibraryID string    `json:"library_id"`
	Token     string    `json:"access_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LoadConnection reads and validates an owner-private connection file.
func LoadConnection(absPath string) (Connection, error) {
	var connection Connection
	contents, err := readConnectionFile(absPath)
	if err != nil || len(contents) > maxConnectionBytes {
		return Connection{}, errConnectionFile
	}
	if analysis.DecodeStrict(contents, &connection) != nil || validateConnection(connection) != nil {
		return Connection{}, errInvalidConnection
	}
	return connection, nil
}

// SaveConnection creates a new owner-private connection file without replacing
// an existing path.
func SaveConnection(absPath string, connection Connection) error {
	if validateConnection(connection) != nil {
		return errInvalidConnection
	}
	contents, err := json.Marshal(connection)
	if err != nil || len(contents) > maxConnectionBytes {
		return errInvalidConnection
	}
	if err := writeConnectionFile(absPath, contents); err != nil {
		return errConnectionFile
	}
	return nil
}

func validateConnection(connection Connection) error {
	if connection.Version != connectionVersion || !analysis.ValidUUID(connection.AccessID) ||
		!analysis.ValidUUID(connection.LibraryID) || connection.ExpiresAt.IsZero() ||
		!connection.ExpiresAt.After(time.Now()) {
		return errInvalidConnection
	}
	if _, err := analysis.ActorForToken(connection.Token); err != nil {
		return errInvalidConnection
	}
	if _, err := endpointRoot(connection.Endpoint); err != nil {
		return errInvalidConnection
	}
	return nil
}

func endpointRoot(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Opaque != "" || u.User != nil || u.Host == "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" ||
		u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return nil, errInvalidConnection
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "https"
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, errInvalidConnection
		}
		u.Scheme = "http"
	default:
		return nil, errInvalidConnection
	}
	u.Path = ""
	u.RawPath = ""
	return u, nil
}
