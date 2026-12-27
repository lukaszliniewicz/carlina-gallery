// Package cpuinstall owns only the optional fixed local CPU embedding payload.
// Callers own signed-release admission, the setup lock, keys and service lifecycle.
package cpuinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"

	openclipassets "github.com/lukaszliniewicz/carlina-gallery/services/openclip"
)

const Root = "/opt/carlina-gallery/local-ai"
const profileName = "siglip2-cpu-ubuntu2404-amd64-v1"

// Result is deliberately free of paths, URLs, secrets and command diagnostics.
type Result struct {
	Status        string `json:"status"`
	DownloadBytes int64  `json:"download_bytes"`
}

var (
	ErrUnavailable = errors.New("managed_cpu_unavailable")
	ErrPermission  = errors.New("managed_cpu_requires_root")
	ErrProfile     = errors.New("managed_cpu_profile_invalid")
	ErrConflict    = errors.New("managed_cpu_payload_conflict")
	ErrSpace       = errors.New("managed_cpu_insufficient_space")
	ErrDownload    = errors.New("managed_cpu_download_failed")
	ErrCommand     = errors.New("managed_cpu_command_failed")
	ErrVerify      = errors.New("managed_cpu_verification_failed")
	ErrCanceled    = errors.New("managed_cpu_canceled")
	ErrFilesystem  = errors.New("managed_cpu_filesystem_failed")
)

type artifact struct {
	Filename string `json:"filename"`
	Target   string `json:"target"`
	Bytes    int64  `json:"bytes"`
	SHA256   string `json:"sha256"`
	URL      string `json:"url"`
	Package  string `json:"package,omitempty"`
	Version  string `json:"version,omitempty"`
}
type profile struct {
	Version           int        `json:"version"`
	Profile           string     `json:"profile"`
	Python            string     `json:"python"`
	ModelRevision     string     `json:"model_revision"`
	ModelConfigSHA256 string     `json:"model_config_sha256"`
	Wheels            []artifact `json:"wheels"`
	ModelFiles        []artifact `json:"model_files"`
}
type payload struct {
	profile        profile
	manifestDigest string
	sourceDigest   string
	sources        map[string][]byte
}

var safePackage = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var safeVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]*$`)

func loadPayload() (payload, error) {
	manifest, e := openclipassets.Files.ReadFile("ubuntu-cpu-artifacts.json")
	if e != nil {
		return payload{}, ErrProfile
	}
	p, e := decodeProfile(manifest)
	if e != nil {
		return payload{}, e
	}
	sources := map[string][]byte{}
	for _, name := range []string{"__init__.py", "server.py"} {
		b, e := openclipassets.Files.ReadFile("src/carlina_openclip/" + name)
		if e != nil || len(b) == 0 {
			return payload{}, ErrProfile
		}
		sources["service/carlina_openclip/"+name] = b
	}
	return payload{p, digestBytes(manifest), digestSources(sources), sources}, nil
}
func decodeProfile(manifest []byte) (profile, error) {
	var p profile
	dec := json.NewDecoder(strings.NewReader(string(manifest)))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || p.Version != 1 || p.Profile != profileName || p.Python != "3.12" || len(p.Wheels) != 40 || len(p.ModelFiles) != 5 || !validDigest(p.ModelConfigSHA256) || !strings.HasPrefix(p.ModelRevision, "sha256:") || !validDigest(strings.TrimPrefix(p.ModelRevision, "sha256:")) {
		return profile{}, ErrProfile
	}
	seen, packages := map[string]bool{}, map[string]bool{}
	for _, a := range p.artifacts() {
		if !validDigest(a.SHA256) || a.Bytes <= 0 || a.Bytes > 4<<30 || path.Base(a.Filename) != a.Filename || a.Filename == "." || a.Filename == ".." || !safeRelative(a.Target) || seen[a.Target] || !trustedURL(a.URL) {
			return profile{}, ErrProfile
		}
		seen[a.Target] = true
	}
	for _, a := range p.Wheels {
		name := canonicalPackage(a.Package)
		if a.Target != "wheels/"+a.Filename || !strings.HasSuffix(a.Filename, ".whl") || !safePackage.MatchString(a.Package) || !safeVersion.MatchString(a.Version) || packages[name] {
			return profile{}, ErrProfile
		}
		packages[name] = true
	}
	expected := map[string]bool{"models/ViT-B-16-SigLIP2.safetensors": true, "models/ViT-B-16-SigLIP2/open_clip_config.json": true, "models/ViT-B-16-SigLIP2/special_tokens_map.json": true, "models/ViT-B-16-SigLIP2/tokenizer.json": true, "models/ViT-B-16-SigLIP2/tokenizer_config.json": true}
	for _, a := range p.ModelFiles {
		if !expected[a.Target] || a.Package != "" || a.Version != "" {
			return profile{}, ErrProfile
		}
		delete(expected, a.Target)
	}
	if len(expected) != 0 {
		return profile{}, ErrProfile
	}
	return p, nil
}

func digestBytes(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func digestSources(sources map[string][]byte) string {
	names := make([]string, 0, len(sources))
	for n := range sources {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	_, _ = io.WriteString(h, "carlina-managed-cpu-sources-v1\x00")
	for _, n := range names {
		_, _ = io.WriteString(h, n+"\x00")
		_, _ = h.Write(sources[n])
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
func (p profile) artifacts() []artifact {
	return append(append([]artifact(nil), p.Wheels...), p.ModelFiles...)
}
func (p profile) downloadBytes() int64 {
	var n int64
	for _, a := range p.artifacts() {
		n += a.Bytes
	}
	return n
}

// Keep every outward-facing failure in this finite, non-diagnostic vocabulary.
func closedError(err error) error {
	if err == nil {
		return nil
	}
	for _, known := range []error{ErrUnavailable, ErrPermission, ErrProfile, ErrConflict, ErrSpace, ErrDownload, ErrCommand, ErrVerify, ErrCanceled, ErrFilesystem} {
		if errors.Is(err, known) {
			return known
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ErrCanceled
	}
	return ErrFilesystem
}

func validDigest(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == sha256.Size && s == strings.ToLower(s)
}
func safeRelative(s string) bool {
	return s != "" && s != "." && !strings.HasPrefix(s, "/") && path.Clean(s) == s && s != ".." && !strings.HasPrefix(s, "../") && !strings.ContainsAny(s, "\\\x00")
}
func canonicalPackage(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(s), "_", "-"), ".", "-")
}

// Install creates or resumes only the exact embedded profile at Root.
func Install(ctx context.Context) (Result, error) { return installPlatform(ctx) }

// Verify preserves completed payloads and independently owned key material.
func Verify(ctx context.Context) error { return verifyPlatform(ctx) }

// VerifyRemoved succeeds for an absent root or its exact retained ownership
// receipt after payload removal; unknown roots and extra entries fail closed.
func VerifyRemoved(ctx context.Context) error { return verifyRemovedPlatform(ctx) }

// Remove requires the caller to stop the owned service units first. It retains
// the protected root and a small receipt so interrupted cleanup stays owned.
func Remove(ctx context.Context) error { return removePlatform(ctx) }
