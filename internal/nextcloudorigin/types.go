// Package nextcloudorigin owns the dormant, immutable multi-origin Nextcloud
// authority introduced by schema 66.  It deliberately performs no remote I/O
// and is not a replacement for schema 16's current runtime authority.
package nextcloudorigin

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

var (
	ErrInvalid     = errors.New("invalid nextcloud origin authority")
	ErrConflict    = errors.New("conflicting nextcloud origin authority")
	ErrUnavailable = errors.New("nextcloud origin authority unavailable")
)

const (
	NetworkPublic     NetworkPolicy = "public"
	NetworkPrivateLAN NetworkPolicy = "private_lan"

	LifecycleStaged  LifecycleState = "staged"
	LifecycleActive  LifecycleState = "active"
	LifecyclePaused  LifecycleState = "paused"
	LifecycleRetired LifecycleState = "retired"

	ValidationBootstrap   ValidationState = "unvalidated_bootstrap"
	ValidationUnvalidated ValidationState = "unvalidated"
	ValidationFailed      ValidationState = "validation_failed"
	ValidationValidated   ValidationState = "validated"
)

type NetworkPolicy string
type LifecycleState string
type ValidationState string

// Fence is the exact redacted, immutable authority tuple a remote operation
// acquired before leaving PostgreSQL. It contains no credential, path, remote
// response, DNS observation, or other private transport material. Callers
// must pass the same fence to Revalidate in their later publication
// transaction; this package never holds that transaction across remote I/O.
type Fence struct {
	OriginID              string
	OriginRevisionID      string
	LifecycleRevisionID   string
	LifecycleGeneration   int64
	AuthorityGeneration   int64
	AuthorityGenerationID string
	AuthorityDigest       string
	DefinitionDigest      string
	CanonicalOrigin       string
	NetworkPolicy         NetworkPolicy
	State                 LifecycleState
	ValidationState       ValidationState
}

// OriginPin is the durable-object name for the same immutable fence. The
// alias keeps call sites precise without allowing two subtly different
// authority representations to emerge.
type OriginPin = Fence

// NormalizeCanonicalOrigin accepts an HTTPS origin only and returns its one
// Go-owned spelling.  It applies IDNA Lookup mapping, lower-cases DNS/IP
// literals, removes the HTTPS default port, and permits no credentials, query,
// fragment, opaque form, or path other than a harmless trailing slash.
func NormalizeCanonicalOrigin(raw string) (string, error) {
	if raw == "" || raw != strings.TrimSpace(raw) || len(raw) > 2048 || strings.IndexFunc(raw, func(r rune) bool { return r <= 0x1f || r == 0x7f }) >= 0 {
		return "", ErrInvalid
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" || parsed.RawPath != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", ErrInvalid
	}
	if !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return "", ErrInvalid
	}
	if parsed.Port() != "" {
		port, portErr := strconv.ParseUint(parsed.Port(), 10, 16)
		if portErr != nil || port == 0 || parsed.Port() != strconv.FormatUint(port, 10) {
			return "", ErrInvalid
		}
		if port == 443 {
			parsed.Host = parsed.Hostname()
		}
	}
	host, err := normalizeHost(parsed.Hostname())
	if err != nil {
		return "", ErrInvalid
	}
	port := parsed.Port()
	if port == "443" {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	canonical := "https://" + host
	if len(canonical) > 2048 {
		return "", ErrInvalid
	}
	return canonical, nil
}

// ValidCanonicalOrigin verifies that value already has the one canonical
// spelling.  Database migrations use a compatible ASCII-only import check;
// all new command boundaries must use this Go authority.
func ValidCanonicalOrigin(value string) bool {
	canonical, err := NormalizeCanonicalOrigin(value)
	return err == nil && canonical == value
}

func normalizeHost(raw string) (string, error) {
	if strings.Contains(raw, "%") {
		return "", ErrInvalid // IPv6 zone identifiers are not origins.
	}
	if parsedIP := net.ParseIP(raw); parsedIP != nil {
		return strings.ToLower(parsedIP.String()), nil
	}
	if raw == "" || strings.HasSuffix(raw, ".") || len(raw) > 253 {
		return "", ErrInvalid
	}
	ascii, err := idna.Lookup.ToASCII(raw)
	if err != nil || ascii == "" || len(ascii) > 253 {
		return "", ErrInvalid
	}
	ascii = strings.ToLower(ascii)
	for _, label := range strings.Split(ascii, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrInvalid
		}
		for _, character := range label {
			if !((character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-') {
				return "", ErrInvalid
			}
		}
	}
	return ascii, nil
}

// DefinitionDigest is the exact canonical SHA-256 definition binding shared
// with schema 66.  It intentionally contains no account, credential, path,
// DNS/IP observation, or remote response.
func DefinitionDigest(canonicalOrigin string, networkPolicy NetworkPolicy) (string, error) {
	if !ValidCanonicalOrigin(canonicalOrigin) || (networkPolicy != NetworkPublic && networkPolicy != NetworkPrivateLAN) {
		return "", ErrInvalid
	}
	sum := sha256.Sum256([]byte("carlina.nextcloud-origin-definition.v1\n" + canonicalOrigin + "\n" + string(networkPolicy)))
	return hex.EncodeToString(sum[:]), nil
}

var strictUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func uuidShape(value string) bool {
	return strictUUIDPattern.MatchString(value)
}

func validFence(fence Fence) bool {
	if !uuidShape(fence.OriginID) || !uuidShape(fence.OriginRevisionID) || !uuidShape(fence.LifecycleRevisionID) ||
		!uuidShape(fence.AuthorityGenerationID) || fence.LifecycleGeneration < 1 || fence.AuthorityGeneration < 1 ||
		!digestShape(fence.AuthorityDigest) || !digestShape(fence.DefinitionDigest) ||
		!ValidCanonicalOrigin(fence.CanonicalOrigin) ||
		(fence.NetworkPolicy != NetworkPublic && fence.NetworkPolicy != NetworkPrivateLAN) ||
		fence.State != LifecycleActive {
		return false
	}
	definitionDigest, err := DefinitionDigest(fence.CanonicalOrigin, fence.NetworkPolicy)
	if err != nil || definitionDigest != fence.DefinitionDigest {
		return false
	}
	return fence.ValidationState == ValidationValidated || fence.ValidationState == ValidationBootstrap
}
