package setup

import (
	"bytes"
	"encoding/json"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

const installationDigestDomain = "carlina.gallery.setup.installation.v3\x00"

const (
	mapProfileDisabled   = "disabled"
	mapProfileOpenVector = "open-vector"
)

// Profile identifies the small set of host contracts that setup can support.
// It is host intent only; the later inspector proves the actual host.
type Profile string

const (
	ProfileUbuntu2404 Profile = "ubuntu-24.04"
	ProfileWSL2       Profile = "wsl2"
)

// InstallationDocument is the immutable, non-secret host authority from ADR
// 0008. It intentionally contains no active Nextcloud endpoint, current
// release revision, runtime web path, database UUID, credential bytes, DSN,
// password, or token. CurrentReleaseLink is the exact managed symlink; the
// runtime web path is derived as CurrentReleaseLink + "/web" outside this
// pure authority document.
//
// All paths are lexical declarations only. Symlink, mount, ownership, and
// capacity inspection belongs to the privileged setup inspector.
type InstallationDocument struct {
	LocalAI                 bool                        `json:"local_ai"`
	Version                 int                         `json:"version"`
	Digest                  string                      `json:"digest"`
	Profile                 Profile                     `json:"profile"`
	ServiceUser             string                      `json:"service_user"`
	ServiceGroup            string                      `json:"service_group"`
	PostgreSQLCluster       string                      `json:"postgresql_cluster"`
	PostgreSQLRole          string                      `json:"postgresql_role"`
	PostgreSQLDatabase      string                      `json:"postgresql_database"`
	ReleaseRoot             string                      `json:"release_root"`
	ReleaseTrustKeyID       string                      `json:"release_trust_key_id"`
	ReleaseStateFile        string                      `json:"release_state_file"`
	DataRoot                string                      `json:"data_root"`
	ManagedOriginalsRoot    string                      `json:"managed_originals_root"`
	DerivativesRoot         string                      `json:"derivatives_root"`
	StagingRoot             string                      `json:"staging_root"`
	QuarantineRoot          string                      `json:"quarantine_root"`
	BackupRoot              string                      `json:"backup_root"`
	PublicOrigin            string                      `json:"public_origin"`
	ListenOrigin            string                      `json:"listen_origin"`
	AllowedNextcloudOrigins []string                    `json:"allowed_nextcloud_origins"`
	LocalRootManifestFile   string                      `json:"local_root_manifest_file"`
	ActiveKeyID             string                      `json:"active_key_id"`
	ActiveKeyFile           string                      `json:"active_key_file"`
	PreviousKeyManifestFile string                      `json:"previous_key_manifest_file"`
	EnvironmentFile         string                      `json:"environment_file"`
	UnitDirectory           string                      `json:"unit_directory"`
	CurrentReleaseLink      string                      `json:"current_release_link"`
	MediaStackRoot          string                      `json:"media_stack_root"`
	RecoveryDirectory       string                      `json:"recovery_directory"`
	MapProfile              string                      `json:"map_profile"`
	MapOpenVector           *config.OpenVectorMapConfig `json:"map_open_vector"`
}

// openVectorMapDocument is the canonical installation wire representation of
// config.OpenVectorMapConfig. Keeping the process struct at the public config
// boundary avoids a second safety model while retaining the document's strict
// snake-case JSON grammar.
type openVectorMapDocument struct {
	StylePath      string      `json:"style_path"`
	Attribution    string      `json:"attribution"`
	AttributionURL string      `json:"attribution_url"`
	Center         [2]float64  `json:"center"`
	InitialZoom    float64     `json:"initial_zoom"`
	Bounds         *[4]float64 `json:"bounds"`
	MinZoom        *float64    `json:"min_zoom"`
	MaxZoom        *float64    `json:"max_zoom"`
}

type unsignedInstallationDocument struct {
	LocalAI                 bool                   `json:"local_ai"`
	Version                 int                    `json:"version"`
	Profile                 Profile                `json:"profile"`
	ServiceUser             string                 `json:"service_user"`
	ServiceGroup            string                 `json:"service_group"`
	PostgreSQLCluster       string                 `json:"postgresql_cluster"`
	PostgreSQLRole          string                 `json:"postgresql_role"`
	PostgreSQLDatabase      string                 `json:"postgresql_database"`
	ReleaseRoot             string                 `json:"release_root"`
	ReleaseTrustKeyID       string                 `json:"release_trust_key_id"`
	ReleaseStateFile        string                 `json:"release_state_file"`
	DataRoot                string                 `json:"data_root"`
	ManagedOriginalsRoot    string                 `json:"managed_originals_root"`
	DerivativesRoot         string                 `json:"derivatives_root"`
	StagingRoot             string                 `json:"staging_root"`
	QuarantineRoot          string                 `json:"quarantine_root"`
	BackupRoot              string                 `json:"backup_root"`
	PublicOrigin            string                 `json:"public_origin"`
	ListenOrigin            string                 `json:"listen_origin"`
	AllowedNextcloudOrigins []string               `json:"allowed_nextcloud_origins"`
	LocalRootManifestFile   string                 `json:"local_root_manifest_file"`
	ActiveKeyID             string                 `json:"active_key_id"`
	ActiveKeyFile           string                 `json:"active_key_file"`
	PreviousKeyManifestFile string                 `json:"previous_key_manifest_file"`
	EnvironmentFile         string                 `json:"environment_file"`
	UnitDirectory           string                 `json:"unit_directory"`
	CurrentReleaseLink      string                 `json:"current_release_link"`
	MediaStackRoot          string                 `json:"media_stack_root"`
	RecoveryDirectory       string                 `json:"recovery_directory"`
	MapProfile              string                 `json:"map_profile"`
	MapOpenVector           *openVectorMapDocument `json:"map_open_vector"`
}

// MarshalJSON keeps the installation document's nested map authority in the
// same explicit canonical grammar as the enclosing document. Parsing never
// relies on this method: ParseInstallationDocument additionally rejects every
// unknown, duplicate, or trailing nested field before checking byte equality.
func (document InstallationDocument) MarshalJSON() ([]byte, error) {
	type alias InstallationDocument
	return json.Marshal(struct {
		MapOpenVector *openVectorMapDocument `json:"map_open_vector"`
		alias
	}{
		MapOpenVector: installationMapDocument(document.MapOpenVector),
		alias:         alias(document),
	})
}

func (document InstallationDocument) unsigned() unsignedInstallationDocument {
	return unsignedInstallationDocument{
		LocalAI: document.LocalAI, Version: document.Version, Profile: document.Profile,
		ServiceUser: document.ServiceUser, ServiceGroup: document.ServiceGroup,
		PostgreSQLCluster: document.PostgreSQLCluster, PostgreSQLRole: document.PostgreSQLRole,
		PostgreSQLDatabase: document.PostgreSQLDatabase, ReleaseRoot: document.ReleaseRoot,
		ReleaseTrustKeyID: document.ReleaseTrustKeyID, ReleaseStateFile: document.ReleaseStateFile,
		DataRoot: document.DataRoot, ManagedOriginalsRoot: document.ManagedOriginalsRoot,
		DerivativesRoot: document.DerivativesRoot, StagingRoot: document.StagingRoot,
		QuarantineRoot: document.QuarantineRoot, BackupRoot: document.BackupRoot,
		PublicOrigin: document.PublicOrigin, ListenOrigin: document.ListenOrigin,
		AllowedNextcloudOrigins: append([]string(nil), document.AllowedNextcloudOrigins...),
		LocalRootManifestFile:   document.LocalRootManifestFile, ActiveKeyID: document.ActiveKeyID,
		ActiveKeyFile: document.ActiveKeyFile, PreviousKeyManifestFile: document.PreviousKeyManifestFile,
		EnvironmentFile: document.EnvironmentFile, UnitDirectory: document.UnitDirectory,
		CurrentReleaseLink: document.CurrentReleaseLink, MediaStackRoot: document.MediaStackRoot,
		RecoveryDirectory: document.RecoveryDirectory,
		MapProfile:        document.MapProfile, MapOpenVector: installationMapDocument(document.MapOpenVector),
	}
}

// SealInstallationDocument validates a candidate and attaches its
// domain-separated digest. It does not write the document and does not accept
// a supplied digest as authority.
func SealInstallationDocument(document InstallationDocument) (InstallationDocument, error) {
	document.MapOpenVector = cloneOpenVectorMapConfig(document.MapOpenVector)
	document.Digest = ""
	if !validInstallation(document, false) {
		return InstallationDocument{}, ErrInvalidInstallationDocument
	}
	digest, err := canonicalDigest(installationDigestDomain, document.unsigned())
	if err != nil {
		return InstallationDocument{}, ErrInvalidInstallationDocument
	}
	document.Digest = digest
	return document, nil
}

// MarshalInstallationDocument returns the only accepted persistent encoding.
// It refuses stale or missing digests instead of silently resealing authority.
func MarshalInstallationDocument(document InstallationDocument) ([]byte, error) {
	if !validInstallation(document, true) {
		return nil, ErrInvalidInstallationDocument
	}
	digest, err := canonicalDigest(installationDigestDomain, document.unsigned())
	if err != nil || document.Digest != digest {
		return nil, ErrInvalidInstallationDocument
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, ErrInvalidInstallationDocument
	}
	return encoded, nil
}

// ParseInstallationDocument accepts one exact canonical encoding with a valid
// digest. This rejects reordered, whitespace-altered, duplicate, unknown, and
// trailing JSON before any future setup adapter can act on it.
func ParseInstallationDocument(encoded []byte) (InstallationDocument, error) {
	fields, err := decodeJSONObject(encoded)
	if err != nil || !exactFields(fields,
		"local_ai", "version", "digest", "profile", "service_user", "service_group",
		"postgresql_cluster", "postgresql_role", "postgresql_database",
		"release_root", "release_trust_key_id", "release_state_file", "data_root",
		"managed_originals_root", "derivatives_root", "staging_root", "quarantine_root",
		"backup_root", "public_origin", "listen_origin", "allowed_nextcloud_origins",
		"local_root_manifest_file", "active_key_id", "active_key_file",
		"previous_key_manifest_file", "environment_file", "unit_directory", "current_release_link",
		"media_stack_root", "recovery_directory", "map_profile", "map_open_vector") {
		return InstallationDocument{}, ErrInvalidInstallationDocument
	}
	var document InstallationDocument
	if !decodeInstallationFields(fields, &document) || !decodeMapAuthority(fields, &document) || !validInstallation(document, true) {
		return InstallationDocument{}, ErrInvalidInstallationDocument
	}
	canonical, err := MarshalInstallationDocument(document)
	if err != nil || !bytes.Equal(encoded, canonical) {
		return InstallationDocument{}, ErrInvalidInstallationDocument
	}
	return document, nil
}

func decodeInstallationFields(fields map[string]json.RawMessage, document *InstallationDocument) bool {
	if !bytes.Equal(fields["local_ai"], []byte("true")) && !bytes.Equal(fields["local_ai"], []byte("false")) {
		return false
	}
	values := []struct {
		name   string
		target any
	}{
		{"local_ai", &document.LocalAI}, {"version", &document.Version}, {"digest", &document.Digest}, {"profile", &document.Profile},
		{"service_user", &document.ServiceUser}, {"service_group", &document.ServiceGroup},
		{"postgresql_cluster", &document.PostgreSQLCluster}, {"postgresql_role", &document.PostgreSQLRole},
		{"postgresql_database", &document.PostgreSQLDatabase}, {"release_root", &document.ReleaseRoot},
		{"release_trust_key_id", &document.ReleaseTrustKeyID}, {"release_state_file", &document.ReleaseStateFile},
		{"data_root", &document.DataRoot}, {"managed_originals_root", &document.ManagedOriginalsRoot},
		{"derivatives_root", &document.DerivativesRoot}, {"staging_root", &document.StagingRoot},
		{"quarantine_root", &document.QuarantineRoot}, {"backup_root", &document.BackupRoot},
		{"public_origin", &document.PublicOrigin}, {"listen_origin", &document.ListenOrigin},
		{"allowed_nextcloud_origins", &document.AllowedNextcloudOrigins},
		{"local_root_manifest_file", &document.LocalRootManifestFile}, {"active_key_id", &document.ActiveKeyID},
		{"active_key_file", &document.ActiveKeyFile}, {"previous_key_manifest_file", &document.PreviousKeyManifestFile},
		{"environment_file", &document.EnvironmentFile}, {"unit_directory", &document.UnitDirectory},
		{"current_release_link", &document.CurrentReleaseLink}, {"media_stack_root", &document.MediaStackRoot},
		{"recovery_directory", &document.RecoveryDirectory},
	}
	for _, value := range values {
		if decodeValue(fields[value.name], value.target) != nil {
			return false
		}
	}
	return true
}

func decodeMapAuthority(fields map[string]json.RawMessage, document *InstallationDocument) bool {
	if document == nil || decodeValue(fields["map_profile"], &document.MapProfile) != nil {
		return false
	}
	switch document.MapProfile {
	case mapProfileDisabled:
		return bytes.Equal(fields["map_open_vector"], []byte("null"))
	case mapProfileOpenVector:
		profile, ok := decodeOpenVectorMapDocument(fields["map_open_vector"])
		if !ok {
			return false
		}
		document.MapOpenVector = profile
		return true
	default:
		return false
	}
}

func decodeOpenVectorMapDocument(encoded json.RawMessage) (*config.OpenVectorMapConfig, bool) {
	fields, err := decodeJSONObject(encoded)
	if err != nil || !exactFields(fields,
		"style_path", "attribution", "attribution_url", "center", "initial_zoom", "bounds", "min_zoom", "max_zoom") {
		return nil, false
	}
	var wire openVectorMapDocument
	values := []struct {
		name   string
		target any
	}{
		{"style_path", &wire.StylePath}, {"attribution", &wire.Attribution},
		{"attribution_url", &wire.AttributionURL}, {"center", &wire.Center},
		{"initial_zoom", &wire.InitialZoom}, {"bounds", &wire.Bounds},
		{"min_zoom", &wire.MinZoom}, {"max_zoom", &wire.MaxZoom},
	}
	for _, value := range values {
		if decodeValue(fields[value.name], value.target) != nil {
			return nil, false
		}
	}
	profile := config.OpenVectorMapConfig{
		StylePath: wire.StylePath, Attribution: wire.Attribution, AttributionURL: wire.AttributionURL,
		Center: wire.Center, InitialZoom: wire.InitialZoom, Bounds: wire.Bounds, MinZoom: wire.MinZoom, MaxZoom: wire.MaxZoom,
	}
	if profile.Validate() != nil {
		return nil, false
	}
	return cloneOpenVectorMapConfig(&profile), true
}

func installationMapDocument(profile *config.OpenVectorMapConfig) *openVectorMapDocument {
	if profile == nil {
		return nil
	}
	copy := cloneOpenVectorMapConfig(profile)
	return &openVectorMapDocument{
		StylePath: copy.StylePath, Attribution: copy.Attribution, AttributionURL: copy.AttributionURL,
		Center: copy.Center, InitialZoom: copy.InitialZoom, Bounds: copy.Bounds, MinZoom: copy.MinZoom, MaxZoom: copy.MaxZoom,
	}
}

func cloneOpenVectorMapConfig(profile *config.OpenVectorMapConfig) *config.OpenVectorMapConfig {
	if profile == nil {
		return nil
	}
	copy := *profile
	if profile.Bounds != nil {
		bounds := *profile.Bounds
		copy.Bounds = &bounds
	}
	if profile.MinZoom != nil {
		minZoom := *profile.MinZoom
		copy.MinZoom = &minZoom
	}
	if profile.MaxZoom != nil {
		maxZoom := *profile.MaxZoom
		copy.MaxZoom = &maxZoom
	}
	return &copy
}

func validInstallation(document InstallationDocument, requireDigest bool) bool {
	if document.Version != InstallationDocumentVersion ||
		(document.Profile != ProfileUbuntu2404 && document.Profile != ProfileWSL2) ||
		document.ServiceUser != "nc-gallery" || document.ServiceGroup != "nc-gallery" ||
		document.PostgreSQLCluster != "16/main" || document.PostgreSQLRole != "nc-gallery" ||
		document.PostgreSQLDatabase != "carlina_gallery" || !validKeyID(document.ReleaseTrustKeyID) ||
		!validKeyID(document.ActiveKeyID) {
		return false
	}
	if document.MapProfile == mapProfileDisabled {
		if document.MapOpenVector != nil {
			return false
		}
	} else if document.MapProfile != mapProfileOpenVector || document.MapOpenVector == nil || document.MapOpenVector.Validate() != nil {
		return false
	}
	if requireDigest && !validDigest(document.Digest) {
		return false
	}
	if !validCanonicalOrigin(document.PublicOrigin) || !validCanonicalOrigin(document.ListenOrigin) ||
		document.AllowedNextcloudOrigins == nil || len(document.AllowedNextcloudOrigins) > 64 || !canonicalStringSlice(document.AllowedNextcloudOrigins) {
		return false
	}
	for _, origin := range document.AllowedNextcloudOrigins {
		if !validCanonicalOrigin(origin) {
			return false
		}
	}
	if document.ManagedOriginalsRoot != filepath.Join(document.DataRoot, "managed-originals") ||
		document.DerivativesRoot != filepath.Join(document.DataRoot, "derivatives") ||
		document.StagingRoot != filepath.Join(document.DataRoot, "staging") ||
		document.QuarantineRoot != filepath.Join(document.DataRoot, "quarantine") ||
		document.BackupRoot != filepath.Join(document.DataRoot, "backups") {
		return false
	}
	if document.ReleaseStateFile != filepath.Join(document.RecoveryDirectory, "release-state.json") {
		return false
	}
	dataChildren := []string{document.ManagedOriginalsRoot, document.DerivativesRoot, document.StagingRoot, document.QuarantineRoot, document.BackupRoot}
	for _, child := range dataChildren {
		if !validAbsoluteLinuxPath(child) {
			return false
		}
	}
	directories := []string{document.ReleaseRoot, document.CurrentReleaseLink, document.DataRoot, document.UnitDirectory, document.MediaStackRoot, document.RecoveryDirectory}
	files := []string{document.ReleaseStateFile, document.LocalRootManifestFile, document.ActiveKeyFile, document.PreviousKeyManifestFile, document.EnvironmentFile}
	for _, value := range directories {
		if !validAbsoluteLinuxPath(value) {
			return false
		}
	}
	for _, value := range files {
		if !validAbsoluteLinuxPath(value) {
			return false
		}
	}
	return !anyLexicalOverlap(directories, files, document.RecoveryDirectory, document.ReleaseStateFile)
}

func validAbsoluteLinuxPath(value string) bool {
	return value != "/" && len(value) <= maximumPathBytes && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\\") &&
		filepath.IsAbs(value) && filepath.Clean(value) == value
}

// anyLexicalOverlap permits only the declared data-root child relationships
// (which are checked before this function) and one exact release-state file
// below RecoveryDirectory. All other setup paths must be disjoint before the
// filesystem inspector performs stronger symlink, mount, and inode-alias
// checks.
func anyLexicalOverlap(directories, files []string, allowedParent, allowedChild string) bool {
	for first := range directories {
		for second := first + 1; second < len(directories); second++ {
			if lexicalContains(directories[first], directories[second]) || lexicalContains(directories[second], directories[first]) {
				return true
			}
		}
	}
	for _, directory := range directories {
		for _, file := range files {
			if directory == allowedParent && file == allowedChild {
				continue
			}
			if lexicalContains(directory, file) || lexicalContains(file, directory) {
				return true
			}
		}
	}
	for first := range files {
		for second := first + 1; second < len(files); second++ {
			if lexicalContains(files[first], files[second]) || lexicalContains(files[second], files[first]) {
				return true
			}
		}
	}
	return false
}

func lexicalContains(parent, child string) bool {
	if parent == child {
		return true
	}
	relative, err := filepath.Rel(parent, child)
	if err != nil || relative == "." || relative == ".." {
		return err == nil && relative == "."
	}
	return !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func validCanonicalOrigin(value string) bool {
	if value == "" || len(value) > maximumOriginBytes || strings.TrimSpace(value) != value || !utf8.ValidString(value) || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}
	hostname := strings.ToLower(parsed.Hostname())
	if !validOriginHost(hostname) {
		return false
	}
	port := parsed.Port()
	if port != "" {
		parsedPort, portErr := strconv.ParseUint(port, 10, 16)
		if portErr != nil || parsedPort == 0 || port != strconv.FormatUint(parsedPort, 10) ||
			(scheme == "https" && parsedPort == 443) || (scheme == "http" && parsedPort == 80) {
			return false
		}
	}
	if scheme == "http" && !isLoopbackHost(hostname) {
		return false
	}
	host := hostname
	if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return value == scheme+"://"+host
}

func validOriginHost(host string) bool {
	if host == "localhost" || net.ParseIP(host) != nil {
		return true
	}
	if len(host) > 253 || strings.HasSuffix(host, ".") || strings.ContainsAny(host, " /:@[]\\") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if !((character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-') {
				return false
			}
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
