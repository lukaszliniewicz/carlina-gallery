// Package nextcloudsettings keeps the Nextcloud server that an administrator
// chose. There is one server, or none when Nextcloud is off.
package nextcloudsettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/net/idna"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	topic            = "nextcloud"
	maxAddressLength = 2048
)

// SavedAddressSQL is the address of the chosen server as an SQL expression. An
// account can only be used while its server_url equals it. It is empty or null
// when Nextcloud is off.
const SavedAddressSQL = `(SELECT value->>'url' FROM carlina.settings WHERE topic = 'nextcloud')`

// ConnectedSourceSQL says that the gallery has what it takes to read the files of
// a "source": they are on this server, or in a Nextcloud account that has a
// password for the chosen server.
const ConnectedSourceSQL = `(source.kind = 'local_readonly' OR EXISTS (
			SELECT FROM carlina.source_grants AS source_grant
			JOIN carlina.connector_accounts AS account ON account.connector_account_id = source_grant.connector_account_id
			JOIN carlina.connector_credentials AS password ON password.connector_account_id = account.connector_account_id
			WHERE source_grant.source_grant_id = source.nextcloud_source_grant_id AND source_grant.state = 'active'
			  AND account.provider = 'nextcloud' AND account.state = 'active' AND account.user_id = source.created_by
			  AND account.server_url = ` + SavedAddressSQL + `
			  AND password.secret_kind = 'app_password' AND password.state = 'active'
		))`

var (
	// ErrInvalidAddress means that this is not the address of a server, or that it
	// says more than which server it is and in which folder Nextcloud is.
	ErrInvalidAddress = errors.New("the Nextcloud address is not valid")

	// ErrNotEncrypted means that the address begins with http://, and that nobody
	// has said that the server is in the own network. Everybody on the way there
	// could read the passwords.
	ErrNotEncrypted = errors.New("only a Nextcloud in the own network can do without HTTPS")

	// ErrSwitchedOff means that no server is saved. Work that needs one can wait
	// until there is one again.
	ErrSwitchedOff = errors.New("Nextcloud is switched off")

	// ErrChanged means that another server has been saved since work with this
	// one began.
	ErrChanged = errors.New("the saved Nextcloud server has changed")
)

// Server is the Nextcloud server that an administrator chose.
type Server struct {
	// URL is the scheme, the host, a port that is not the usual one, and the folder
	// that Nextcloud is in, if any. It is empty when Nextcloud is off.
	URL string `json:"url"`
	// OwnNetwork is true for a server with a private address. Only then may the
	// gallery connect to one, and it then connects to no other. Without it, only
	// HTTPS is allowed.
	OwnNetwork bool `json:"own_network"`
}

// PlainHTTP says that nothing between the gallery and the server is encrypted.
func (server Server) PlainHTTP() bool { return strings.HasPrefix(server.URL, "http://") }

// Normalized returns the server with the one spelling of its address, or why the
// gallery may not use it.
func (server Server) Normalized() (Server, error) {
	address, err := NormalizeAddress(server.URL)
	if err != nil {
		return Server{}, err
	}
	server.URL = address
	if server.PlainHTTP() && !server.OwnNetwork {
		return Server{}, ErrNotEncrypted
	}
	return server, nil
}

// Service reads and saves the chosen server.
type Service struct {
	records  *settings.Records
	accounts *identity.Repository
}

func New(records *settings.Records, accounts *identity.Repository) *Service {
	return &Service{records: records, accounts: accounts}
}

func (service *Service) Server(ctx context.Context) (Server, error) {
	var chosen Server
	err := service.records.Read(ctx, topic, &chosen)
	return chosen, err
}

// Accounts counts the accounts that are connected or have to be connected again.
func (service *Service) Accounts(ctx context.Context) (int, error) {
	return service.accounts.CountNextcloudAccounts(ctx)
}

// SaveServer replaces the chosen server and returns it as it was saved. Another
// address means that the same Nextcloud has moved: its accounts move along and
// have to be connected again. An empty address leaves them as they are.
func (service *Service) SaveServer(ctx context.Context, actor settings.Actor, chosen Server) (Server, error) {
	if chosen.URL != "" {
		var err error
		if chosen, err = chosen.Normalized(); err != nil {
			return Server{}, err
		}
	}
	err := service.records.Change(ctx, actor, topic, func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error) {
		var previous Server
		if err := json.Unmarshal(current, &previous); err != nil {
			return nil, fmt.Errorf("decode the saved Nextcloud server: %w", err)
		}
		if chosen.URL == "" {
			// The accounts stay at the last address, and so does what is known of it.
			chosen.OwnNetwork = previous.OwnNetwork
			return chosen, nil
		}
		return chosen, service.accounts.MoveNextcloudAccounts(ctx, transaction, chosen.URL, previous.OwnNetwork)
	})
	return chosen, err
}

// RequireAddress fails unless the address is still the saved one, and keeps it
// saved until the transaction ends. It has to be the first statement of a
// transaction that stores what a server answered, because a change of the
// address locks the setting before the accounts.
func RequireAddress(ctx context.Context, transaction pgx.Tx, address string) error {
	var saved Server
	if err := settings.ReadForShare(ctx, transaction, topic, &saved); err != nil {
		return err
	}
	switch saved.URL {
	case "":
		return ErrSwitchedOff
	case address:
		return nil
	default:
		return ErrChanged
	}
}

// NormalizeAddress returns the one spelling of the address of a server with the
// folder that Nextcloud is in. It refuses credentials, a query and a fragment.
func NormalizeAddress(raw string) (string, error) {
	if raw != strings.TrimSpace(raw) || len(raw) > maxAddressLength || strings.ContainsFunc(raw, isControl) {
		return "", ErrInvalidAddress
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.ForceQuery || parsed.Fragment != "" || strings.HasSuffix(raw, "#") {
		return "", ErrInvalidAddress
	}
	folder := strings.TrimSuffix(parsed.EscapedPath(), "/")
	if !isFolder(folder) {
		return "", ErrInvalidAddress
	}
	host, err := normalizeHost(parsed.Hostname())
	if err != nil {
		return "", err
	}
	port := parsed.Port()
	if port == "" && strings.HasSuffix(parsed.Host, ":") {
		return "", ErrInvalidAddress
	}
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 || port != strconv.FormatUint(number, 10) {
			return "", ErrInvalidAddress
		}
		if usual := map[string]uint64{"https": 443, "http": 80}; number != usual[parsed.Scheme] {
			host += ":" + port
		}
	}
	return parsed.Scheme + "://" + host + folder, nil
}

// isFolder accepts nothing that could have a second spelling, or lead out of the
// folder again.
func isFolder(path string) bool {
	if path == "" {
		return true
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if name == "" || name == "." || name == ".." || strings.ContainsFunc(name, func(character rune) bool {
			return notInHostName(character) && (character < 'A' || character > 'Z') && !strings.ContainsRune("._~", character)
		}) {
			return false
		}
	}
	return true
}

func isControl(character rune) bool {
	return character < 0x20 || character == 0x7f
}

func normalizeHost(raw string) (string, error) {
	// An address with a zone only has a meaning on one machine.
	if strings.Contains(raw, "%") {
		return "", ErrInvalidAddress
	}
	if address := net.ParseIP(raw); address != nil {
		raw = address.String()
		if strings.Contains(raw, ":") {
			raw = "[" + raw + "]"
		}
		return raw, nil
	}
	ascii, err := idna.Lookup.ToASCII(raw)
	if err != nil || len(ascii) > 253 {
		return "", ErrInvalidAddress
	}
	for label := range strings.SplitSeq(ascii, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") ||
			strings.ContainsFunc(label, notInHostName) {
			return "", ErrInvalidAddress
		}
	}
	return ascii, nil
}

func notInHostName(character rune) bool {
	return (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-'
}
