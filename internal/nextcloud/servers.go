package nextcloud

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

// SavedServer reads the server that an administrator chose.
type SavedServer interface {
	Server(context.Context) (nextcloudsettings.Server, error)
}

// Servers connects to the saved Nextcloud server. It reads the setting again
// for every connection, every request and every new network connection, so a
// change is in effect at once in every process.
type Servers struct {
	saved   SavedServer
	timeout time.Duration
	options boundClientOptions // for tests

	mu      sync.Mutex
	server  nextcloudsettings.Server
	current *Client // for server
}

func NewServers(saved SavedServer, timeout time.Duration) (*Servers, error) {
	if saved == nil || timeout < time.Second || timeout > 2*time.Minute {
		return nil, fmt.Errorf("Nextcloud needs its setting and a request timeout between one second and two minutes")
	}
	return &Servers{saved: saved, timeout: timeout}, nil
}

// Connection is a client for the server that was saved when it was made. Its
// requests fail once another server has been saved.
type Connection struct {
	Client *Client
	server nextcloudsettings.Server
}

func (connection *Connection) URL() string { return connection.server.URL }

// Publish has to be the first statement of a transaction that stores what the
// server answered. It fails when another address has been saved since.
func (connection *Connection) Publish(ctx context.Context, transaction pgx.Tx) error {
	return nextcloudsettings.RequireAddress(ctx, transaction, connection.server.URL)
}

// Connect returns a client for the saved server.
func (servers *Servers) Connect(ctx context.Context) (*Connection, error) {
	server, err := servers.saved.Server(ctx)
	if err != nil {
		return nil, err
	}
	if server.URL == "" {
		return nil, nextcloudsettings.ErrSwitchedOff
	}
	servers.mu.Lock()
	defer servers.mu.Unlock()
	if servers.current == nil || servers.server != server {
		options := servers.options
		options.Preflight = func(ctx context.Context) error { return servers.require(ctx, server) }
		client, err := newBoundClient(server, servers.timeout, options)
		if err != nil {
			return nil, err
		}
		if servers.current != nil {
			servers.current.httpClient.CloseIdleConnections()
		}
		servers.server, servers.current = server, client
	}
	return &Connection{Client: servers.current, server: server}, nil
}

// ConnectAccount is Connect for work with the password of an account. The
// password was made for the server of the account, so another one never gets it.
func (servers *Servers) ConnectAccount(ctx context.Context, accountURL string) (*Connection, error) {
	connection, err := servers.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if connection.server.URL != accountURL {
		return nil, nextcloudsettings.ErrChanged
	}
	return connection, nil
}

func (servers *Servers) require(ctx context.Context, wanted nextcloudsettings.Server) error {
	server, err := servers.saved.Server(ctx)
	if err != nil {
		return err
	}
	if server.URL == "" {
		return nextcloudsettings.ErrSwitchedOff
	}
	if server != wanted {
		return nextcloudsettings.ErrChanged
	}
	return nil
}

// DeletePassword deletes an app password from the server that issued it, even if
// another one is saved now. It waits while Nextcloud is switched off.
func (servers *Servers) DeletePassword(ctx context.Context, server nextcloudsettings.Server, loginName string, password []byte) error {
	saved, err := servers.Connect(ctx)
	if err != nil {
		return err
	}
	if saved.URL() == server.URL {
		return saved.Client.DeleteAppPassword(ctx, loginName, password)
	}
	client, err := newBoundClient(server, servers.timeout, servers.options)
	if err != nil {
		return err
	}
	defer client.httpClient.CloseIdleConnections()
	return client.DeleteAppPassword(ctx, loginName, password)
}

// Test returns the version of the Nextcloud at an address that need not be
// saved. It sends no password.
func (servers *Servers) Test(ctx context.Context, server nextcloudsettings.Server) (string, error) {
	client, err := newBoundClient(server, servers.timeout, servers.options)
	if err != nil {
		return "", err
	}
	defer client.httpClient.CloseIdleConnections()
	return client.Version(ctx)
}

// Close closes the network connections that wait for another request.
func (servers *Servers) Close() {
	servers.mu.Lock()
	defer servers.mu.Unlock()
	if servers.current != nil {
		servers.current.httpClient.CloseIdleConnections()
	}
}
