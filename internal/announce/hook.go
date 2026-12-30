package announce

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	topic = "change_hook"
	// maximumAddress leaves room in the purpose of the secret.
	maximumAddress = 480
	shortestSecret = 16
	longestSecret  = 256
	answerTimeout  = 10 * time.Second

	// SignatureHeader has the time of the request in seconds and the HMAC-SHA256 of that,
	// a dot and the body: "t=1767225600,v1=5257a869...".
	SignatureHeader = "Carlina-Signature"
)

var (
	// ErrInvalidAddress means that this is no address for a request.
	ErrInvalidAddress = errors.New("the address is not valid")
	// ErrInvalidSecret means that the secret is too short or too long, or missing for a
	// new address.
	ErrInvalidSecret = errors.New("the secret is not valid")
)

// Hook is the address that hears of every change.
type Hook struct {
	pool       *pgxpool.Pool
	cipher     *identity.CredentialCipher
	folderName func(rootID string) string
	client     func(encrypted bool) *http.Client
}

// NewHook gives access to the settings of the address.
func NewHook(pool *pgxpool.Pool, cipher *identity.CredentialCipher, folderName func(rootID string) string) *Hook {
	return &Hook{pool: pool, cipher: cipher, folderName: folderName, client: hookClient}
}

// HookState is what administrators see. Whether there is a secret needs no word, because
// there is no address without one.
type HookState struct {
	Address string `json:"address"`
	Told
}

type hookRecord struct {
	Address string `json:"address"`
}

func (hook *Hook) State(ctx context.Context) (HookState, error) {
	var state HookState
	err := hook.pool.QueryRow(ctx, `
		SELECT setting.value->>'address', listener.worked_at, COALESCE(listener.problem, '')
		FROM carlina.change_listeners AS listener JOIN carlina.settings AS setting ON setting.topic = $1
		WHERE listener.source_binding_id IS NULL`, topic).Scan(&state.Address, &state.WorkedAt, &state.Problem)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return HookState{}, fmt.Errorf("read the address for changes: %w", err)
	}
	return state, nil
}

// Save changes the address, or ends all of this if it is empty. Without a secret, the
// present one stays, but only for the same address. The gallery then tries the address
// with a request that has no changes.
func (hook *Hook) Save(ctx context.Context, actor settings.Actor, address, secret string) (HookState, error) {
	if err := checkAddress(address); err != nil {
		return HookState{}, err
	}
	if address != "" && secret != "" && (len(secret) < shortestSecret || len(secret) > longestSecret) {
		return HookState{}, ErrInvalidSecret
	}
	if err := settings.NewRecords(hook.pool).Change(ctx, actor, topic, func(ctx context.Context, tx pgx.Tx, current []byte) (any, error) {
		var before hookRecord
		if err := json.Unmarshal(current, &before); err != nil {
			return nil, fmt.Errorf("decode the address for changes: %w", err)
		}
		switch {
		case address == "":
			if _, err := tx.Exec(ctx, `DELETE FROM carlina.change_listeners WHERE source_binding_id IS NULL`); err != nil {
				return nil, fmt.Errorf("forget the address for changes: %w", err)
			}
		case secret != "":
			nonce, ciphertext, err := hook.cipher.Seal(credentialpurpose.ChangeHook(address), []byte(secret))
			if err != nil {
				return nil, fmt.Errorf("encrypt the secret for changes: %w", err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO carlina.change_listeners AS listener (secret_nonce, secret_ciphertext) VALUES ($1, $2)
				ON CONFLICT ((TRUE)) WHERE source_binding_id IS NULL DO UPDATE
				SET secret_nonce = EXCLUDED.secret_nonce, secret_ciphertext = EXCLUDED.secret_ciphertext,
					worked_at = NULL, problem = NULL, failures = 0, next_try_at = clock_timestamp()`, nonce, ciphertext); err != nil {
				return nil, fmt.Errorf("save the secret for changes: %w", err)
			}
		case address != before.Address:
			return nil, ErrInvalidSecret
		}
		return hookRecord{Address: address}, nil
	}); err != nil || address == "" {
		return HookState{}, err
	}
	if err := hook.try(ctx); err != nil {
		return HookState{}, err
	}
	return hook.State(ctx)
}

func (hook *Hook) try(ctx context.Context) error {
	connection, err := hook.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("connect to try an address: %w", err)
	}
	defer connection.Release()
	var listenerID string
	err = connection.QueryRow(ctx, `SELECT listener_id::text FROM carlina.change_listeners WHERE source_binding_id IS NULL`).Scan(&listenerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the address for changes: %w", err)
	}
	problem := hook.send(ctx, nil)
	if _, known := errors.AsType[*Problem](problem); problem != nil && !known {
		return problem
	}
	return record(ctx, connection, listenerID, problem, nil)
}

func checkAddress(address string) error {
	if address == "" {
		return nil
	}
	parsed, err := url.Parse(address)
	if err != nil || len(address) > maximumAddress || parsed.Scheme != "http" && parsed.Scheme != "https" ||
		parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return ErrInvalidAddress
	}
	return nil
}

// toldChange is a change as the address gets it.
type toldChange struct {
	// Folder is the name of the folder that the operator offers. The paths begin there.
	Folder    string    `json:"folder"`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	IsFolder  bool      `json:"is_folder"`
	ChangedAt time.Time `json:"changed_at"`
}

// send makes one request. Nobody hears what the answer says.
func (hook *Hook) send(ctx context.Context, unheard []unheardChange) error {
	var address string
	var nonce, ciphertext []byte
	if err := hook.pool.QueryRow(ctx, `
		SELECT setting.value->>'address', listener.secret_nonce, listener.secret_ciphertext
		FROM carlina.change_listeners AS listener JOIN carlina.settings AS setting ON setting.topic = $1
		WHERE listener.source_binding_id IS NULL`, topic).Scan(&address, &nonce, &ciphertext); err != nil {
		return fmt.Errorf("read the address for changes: %w", err)
	}
	secret, err := hook.cipher.Open(credentialpurpose.ChangeHook(address), nonce, ciphertext)
	if err != nil {
		return fmt.Errorf("decrypt the secret for changes: %w", err)
	}
	defer clearSecret(secret)
	changes := make([]toldChange, 0, len(unheard))
	for _, change := range unheard {
		changes = append(changes, toldChange{Folder: hook.folderName(change.RootID), From: change.From, To: change.To,
			IsFolder: change.IsFolder, ChangedAt: change.ChangedAt.UTC()})
	}
	body, err := json.Marshal(map[string]any{"changes": changes})
	if err != nil {
		return fmt.Errorf("encode changes: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return &Problem{Reason: Unreachable}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "Carlina-Gallery")
	request.Header.Set(SignatureHeader, sign(secret, time.Now(), body))
	response, err := hook.client(request.URL.Scheme == "https").Do(request)
	if err != nil {
		return &Problem{Reason: reasonOf(err)}
	}
	_ = response.Body.Close()
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return nil
	case response.StatusCode >= 300 && response.StatusCode < 400:
		return &Problem{Reason: Redirected}
	}
	return &Problem{Reason: Refused, Cause: fmt.Errorf("status %d", response.StatusCode)}
}

func clearSecret(secret []byte) {
	for index := range secret {
		secret[index] = 0
	}
}

func sign(secret []byte, now time.Time, body []byte) string {
	moment := strconv.FormatInt(now.Unix(), 10)
	signature := hmac.New(sha256.New, secret)
	signature.Write([]byte(moment + "."))
	signature.Write(body)
	return "t=" + moment + ",v1=" + hex.EncodeToString(signature.Sum(nil))
}

// hookClient reaches every address with HTTPS. Without it, everybody on the way could
// read the names of files, so then the address has to be on this computer or in the own
// network.
func hookClient(encrypted bool) *http.Client {
	return newHookClient(encrypted, nil, nil)
}

func newHookClient(encrypted bool, resolver safedial.Resolver, next safedial.ContextDialer) *http.Client {
	dialer := safedial.Dialer{Allowed: func(address netip.Addr) bool {
		return encrypted || address.IsLoopback() || safedial.OwnNetwork(address)
	}, Resolver: resolver, Dialer: next}
	return &http.Client{
		Timeout: answerTimeout,
		// There is nothing to keep open for the next change.
		Transport:     &http.Transport{Proxy: nil, DialContext: dialer.DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: answerTimeout},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func reasonOf(err error) string {
	if errors.Is(err, safedial.ErrRefused) {
		return NotEncrypted
	}
	if _, untrusted := errors.AsType[*tls.CertificateVerificationError](err); untrusted {
		return Certificate
	}
	return Unreachable
}
