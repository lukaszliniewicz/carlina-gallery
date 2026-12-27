package mapruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime/stylespec"
	"golang.org/x/net/idna"
)

const (
	validatorDeadline              = 10 * time.Second
	validatorRequestDeadline       = 3 * time.Second
	maximumStyleBytes        int64 = 1 << 20
	maximumTileJSONBytes     int64 = 256 << 10
	maximumRequests                = 64
	maximumAggregateBytes    int64 = 8 << 20
	maximumJSONDepth               = 64
	maximumJSONNodes               = 100_000
	maximumJSONEntries             = 4_096
	maximumJSONStringBytes         = 64 << 10
	maximumResourceURLBytes        = 2_048
	maximumSpriteIDBytes           = 256
)

// validationRepository is intentionally the whole authority surface required
// by Validator. The validator never accepts a caller-supplied URL, scope, or
// outcome, and it retains no HTTP diagnostics in the map authority.
type validationRepository interface {
	DocumentForValidation(context.Context, Actor, string) (Document, error)
	ReplayValidation(context.Context, Actor, string, string) (Validation, bool, error)
	PublishValidation(context.Context, Actor, ValidationInput, string) (Validation, error)
}

// Validator validates one staged immutable map document against the protected
// public origin before publishing only a closed result to the repository.
type Validator struct {
	repository validationRepository
	publicURL  *url.URL
	client     *http.Client
	styleSpec  *stylespec.Validator
}

type validatorOptions struct{ client *http.Client }

// ValidatorOption configures a Validator construction seam. It is primarily
// useful for tests; production callers should use the default strict client.
type ValidatorOption func(*validatorOptions) error

// WithValidatorHTTPClient injects an HTTP client. A nil client is invalid.
// Final response URL checks remain active even for an injected client.
func WithValidatorHTTPClient(client *http.Client) ValidatorOption {
	return func(options *validatorOptions) error {
		if client == nil {
			return ErrInvalidInput
		}
		options.client = client
		return nil
	}
}

// NewValidator binds validation to cfg.PublicURL's canonical origin. The
// default client deliberately has no proxy, uses system TLS roots, rejects
// redirects, and bounds connection reuse independently of caller contexts.
func NewValidator(repository validationRepository, publicURL string, options ...ValidatorOption) (*Validator, error) {
	if repository == nil || isNilValidationRepository(repository) {
		return nil, ErrInvalidInput
	}
	origin, ok := parseValidatorOrigin(publicURL)
	if !ok {
		return nil, ErrInvalidInput
	}
	configured := validatorOptions{}
	for _, option := range options {
		if option == nil {
			return nil, ErrInvalidInput
		}
		if err := option(&configured); err != nil {
			return nil, ErrInvalidInput
		}
	}
	client := configured.client
	if client == nil {
		client = newValidatorHTTPClient()
	}
	styleSpec, err := stylespec.New()
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Validator{repository: repository, publicURL: origin, client: client, styleSpec: styleSpec}, nil
}

func isNilValidationRepository(repository validationRepository) bool {
	value := reflect.ValueOf(repository)
	return value.Kind() == reflect.Ptr && value.IsNil()
}

func newValidatorHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: validatorRequestDeadline, KeepAlive: 30 * time.Second}
	return &http.Client{
		Timeout: validatorRequestDeadline,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          8,
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   validatorRequestDeadline,
			ResponseHeaderTimeout: validatorRequestDeadline,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("map validation redirects are disabled")
		},
	}
}

// Validate reads the authoritative immutable document, observes only its
// bounded same-origin resource set, then publishes a closed success or failure
// result. Authority and caller cancellation errors are returned; all bounded
// policy, network, and content failures become a failed validation.
func (validator *Validator) Validate(ctx context.Context, actor Actor, documentID, idempotencyKey string) (Validation, error) {
	if ctx == nil || validator == nil || validator.repository == nil || validator.publicURL == nil || validator.client == nil || !validUUID(documentID) || !validIdempotency(idempotencyKey) {
		return Validation{}, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return Validation{}, err
	}
	if _, ok := normalizeActor(actor); !ok {
		return Validation{}, ErrInvalidInput
	}
	if validation, found, err := validator.repository.ReplayValidation(ctx, actor, documentID, idempotencyKey); err != nil || found {
		return validation, err
	}
	document, err := validator.repository.DocumentForValidation(ctx, actor, documentID)
	if err != nil {
		return Validation{}, err
	}
	if !validValidatorDocument(document, documentID) {
		return Validation{}, ErrInvalidInput
	}
	if document.Profile == ProfileDisabled {
		scope := ValidatorScopeDigest("map-profile-validator-v1", validator.originKey(), "disabled", document.DocumentDigest, "succeeded")
		return validator.publish(ctx, actor, ValidationInput{DocumentID: document.DocumentID, ValidatorScopeDigest: scope, State: "succeeded"}, idempotencyKey)
	}

	observationContext, cancel := context.WithTimeout(ctx, validatorDeadline)
	defer cancel()
	evidence, failure := validator.observeOpenVector(observationContext, document)
	if ctx.Err() != nil {
		return Validation{}, ctx.Err()
	}
	state := "succeeded"
	var scope string
	if failure != "" {
		state = "failed"
		scope = ValidatorScopeDigest("map-profile-validator-v1", validator.originKey(), document.DocumentDigest, "failed", failure)
	} else {
		parts := append([]string{"map-profile-validator-v1", validator.originKey(), document.DocumentDigest, "succeeded"}, evidence...)
		scope = ValidatorScopeDigest(parts...)
	}
	return validator.publish(ctx, actor, ValidationInput{DocumentID: document.DocumentID, ValidatorScopeDigest: scope, State: state}, idempotencyKey)
}

func (validator *Validator) publish(ctx context.Context, actor Actor, input ValidationInput, idempotencyKey string) (Validation, error) {
	validation, err := validator.repository.PublishValidation(ctx, actor, input, idempotencyKey)
	if !errors.Is(err, ErrConflict) {
		return validation, err
	}
	// A concurrent equal-key request may have committed after the preflight.
	// Its durable result owns the key even if the remote observation changed.
	replay, found, replayErr := validator.repository.ReplayValidation(ctx, actor, input.DocumentID, idempotencyKey)
	if replayErr != nil || !found {
		return Validation{}, err
	}
	return replay, nil
}

func validValidatorDocument(document Document, documentID string) bool {
	if document.DocumentID != documentID || !validUUID(document.DocumentID) || !validDigest(document.DocumentDigest) || document.DocumentVersion != DocumentVersion {
		return false
	}
	if document.Profile == ProfileDisabled {
		return document.OpenVector == nil
	}
	return document.Profile == ProfileOpenVector && document.OpenVector != nil && document.OpenVector.Validate() == nil
}

func (validator *Validator) observeOpenVector(ctx context.Context, document Document) ([]string, string) {
	styleURL, ok := validator.styleURL(document.OpenVector.StylePath)
	if !ok {
		return nil, "policy"
	}
	budget := validatorBudget{}
	style, digest, failure := validator.fetchJSON(ctx, styleURL.String(), maximumStyleBytes, &budget)
	if failure != "" {
		return nil, failure
	}
	evidence := []string{"style:" + digest}
	validStyle, err := validator.styleSpec.Validate(ctx, style.raw)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "network"
		}
		return nil, "content"
	}
	if !validStyle {
		return nil, "content"
	}
	sources, failure := validator.validateStyle(style.value)
	if failure != "" {
		return nil, failure
	}
	for _, source := range sources {
		if source.tileJSONURL == "" {
			continue
		}
		tileJSON, tileDigest, failure := validator.fetchJSON(ctx, source.tileJSONURL, maximumTileJSONBytes, &budget)
		if failure != "" {
			return nil, failure
		}
		if failure := validator.validateTileJSON(tileJSON.value); failure != "" {
			return nil, failure
		}
		evidence = append(evidence, "tilejson:"+tileDigest)
	}
	return evidence, ""
}

type validatorBudget struct {
	requests int
	bytes    int64
}

type fetchedJSON struct {
	value any
	raw   string
}

func (validator *Validator) fetchJSON(ctx context.Context, resourceURL string, individualLimit int64, budget *validatorBudget) (fetchedJSON, string, string) {
	if ctx == nil || budget == nil || budget.requests >= maximumRequests || budget.bytes >= maximumAggregateBytes {
		return fetchedJSON{}, "", "network"
	}
	parsed, ok := validator.sameOriginResourceURL(resourceURL, nil)
	if !ok {
		return fetchedJSON{}, "", "policy"
	}
	requestContext, cancel := context.WithTimeout(ctx, validatorRequestDeadline)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return fetchedJSON{}, "", "policy"
	}
	response, err := validator.client.Do(request)
	budget.requests++
	if err != nil {
		if ctx.Err() != nil {
			return fetchedJSON{}, "", "network"
		}
		return fetchedJSON{}, "", "network"
	}
	defer response.Body.Close()
	// An injected client may follow redirects, so the final request is checked
	// as well as the client default's explicit redirect rejection.
	if response.Request == nil || response.Request.URL == nil || response.Request.URL.String() != parsed.String() {
		return fetchedJSON{}, "", "policy"
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices || !jsonContentType(response.Header.Get("Content-Type")) {
		return fetchedJSON{}, "", "content"
	}
	remaining := maximumAggregateBytes - budget.bytes
	limit := individualLimit
	if remaining < limit {
		limit = remaining
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return fetchedJSON{}, "", "network"
	}
	if int64(len(body)) > limit {
		return fetchedJSON{}, "", "content"
	}
	budget.bytes += int64(len(body))
	value, ok := decodeValidatorJSON(body)
	if !ok {
		return fetchedJSON{}, "", "content"
	}
	sum := sha256.Sum256(body)
	return fetchedJSON{value: value, raw: string(body)}, hex.EncodeToString(sum[:]), ""
}

func jsonContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	return mediaType == "application/json" || (strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

func decodeValidatorJSON(body []byte) (any, bool) {
	if !validJSONStructure(body) {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return value, validJSONValue(value, 0, new(int))
}

func validJSONStructure(body []byte) bool {
	depth := 0
	inString, escaped := false, false
	for _, b := range body {
		if inString {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maximumJSONDepth {
				return false
			}
		case '}', ']':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return !inString && !escaped && depth == 0
}

func validJSONValue(value any, depth int, nodes *int) bool {
	if depth > maximumJSONDepth || nodes == nil {
		return false
	}
	*nodes++
	if *nodes > maximumJSONNodes {
		return false
	}
	switch typed := value.(type) {
	case string:
		return len(typed) <= maximumJSONStringBytes && utf8.ValidString(typed)
	case []any:
		if len(typed) > maximumJSONEntries {
			return false
		}
		for _, item := range typed {
			if !validJSONValue(item, depth+1, nodes) {
				return false
			}
		}
	case map[string]any:
		if len(typed) > maximumJSONEntries {
			return false
		}
		for key, item := range typed {
			if len(key) > maximumJSONStringBytes || !utf8.ValidString(key) || !validJSONValue(item, depth+1, nodes) {
				return false
			}
		}
	}
	return true
}

type vectorSource struct {
	name        string
	tileJSONURL string
}

func (validator *Validator) validateStyle(value any) ([]vectorSource, string) {
	style, ok := value.(map[string]any)
	if !ok || style == nil || !isStyleVersionEight(style["version"]) {
		return nil, "content"
	}
	for _, forbidden := range []string{"imports", "fragment", "font-faces"} {
		if _, found := style[forbidden]; found {
			return nil, "policy"
		}
	}
	sourcesValue, ok := style["sources"]
	if !ok {
		return nil, "content"
	}
	sources, ok := sourcesValue.(map[string]any)
	if !ok || sources == nil {
		return nil, "content"
	}
	layers, ok := style["layers"].([]any)
	if !ok || layers == nil {
		return nil, "content"
	}
	if failure := validator.validateGlyphs(style["glyphs"]); failure != "" {
		return nil, failure
	}
	if failure := validator.validateSprite(style["sprite"]); failure != "" {
		return nil, failure
	}
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	if failure := validateStyleLayers(layers, sources); failure != "" {
		return nil, failure
	}
	result := make([]vectorSource, 0, len(names))
	for _, name := range names {
		source, ok := sources[name].(map[string]any)
		if !ok || source == nil || sourceString(source, "type") != "vector" {
			return nil, "policy"
		}
		if !validVectorSourceOptions(source) {
			return nil, "content"
		}
		urlValue, hasURL := source["url"]
		tilesValue, hasTiles := source["tiles"]
		if hasURL == hasTiles {
			return nil, "policy"
		}
		if hasURL {
			raw, ok := urlValue.(string)
			if !ok {
				return nil, "content"
			}
			parsed, valid := validator.sameOriginResourceURL(raw, noTemplatePlaceholders)
			if !valid {
				return nil, "policy"
			}
			result = append(result, vectorSource{name: name, tileJSONURL: parsed.String()})
			continue
		}
		if failure := validator.validateTiles(tilesValue); failure != "" {
			return nil, failure
		}
		result = append(result, vectorSource{name: name})
	}
	return result, ""
}

func validateStyleLayers(layers []any, sources map[string]any) string {
	ids := make(map[string]struct{}, len(layers))
	sourcedTypes := map[string]bool{"fill": true, "line": true, "symbol": true, "circle": true, "heatmap": true, "fill-extrusion": true}
	allowedKeys := map[string]bool{"id": true, "type": true, "metadata": true, "source": true, "source-layer": true, "minzoom": true, "maxzoom": true, "filter": true, "layout": true, "paint": true}
	for _, item := range layers {
		layer, ok := item.(map[string]any)
		if !ok || layer == nil {
			return "content"
		}
		for key := range layer {
			if !allowedKeys[key] {
				return "content"
			}
		}
		id, idOK := layer["id"].(string)
		layerType, typeOK := layer["type"].(string)
		if !idOK || id == "" || !typeOK || layerType == "" {
			return "content"
		}
		if _, duplicate := ids[id]; duplicate {
			return "content"
		}
		ids[id] = struct{}{}
		if layerType == "background" {
			if _, hasSource := layer["source"]; hasSource {
				return "content"
			}
			if _, hasSourceLayer := layer["source-layer"]; hasSourceLayer {
				return "content"
			}
		} else if sourcedTypes[layerType] {
			source, sourceOK := layer["source"].(string)
			sourceLayer, sourceLayerOK := layer["source-layer"].(string)
			if !sourceOK || source == "" || !sourceLayerOK || sourceLayer == "" {
				return "content"
			}
			if _, found := sources[source]; !found {
				return "content"
			}
		} else {
			return "policy"
		}
		if !validOptionalZoomRange(layer) || !optionalObject(layer, "metadata") || !optionalObject(layer, "layout") || !optionalObject(layer, "paint") {
			return "content"
		}
		if filter, found := layer["filter"]; found {
			if _, ok := filter.([]any); !ok {
				return "content"
			}
		}
	}
	return ""
}

func validVectorSourceOptions(source map[string]any) bool {
	allowed := map[string]bool{"type": true, "url": true, "tiles": true, "bounds": true, "scheme": true, "minzoom": true, "maxzoom": true, "attribution": true, "volatile": true, "promoteId": true}
	for key := range source {
		if !allowed[key] {
			return false
		}
	}
	if !validOptionalZoomRange(source) {
		return false
	}
	if scheme, found := source["scheme"]; found {
		value, ok := scheme.(string)
		if !ok || (value != "xyz" && value != "tms") {
			return false
		}
	}
	if attribution, found := source["attribution"]; found {
		if _, ok := attribution.(string); !ok {
			return false
		}
	}
	if volatile, found := source["volatile"]; found {
		if _, ok := volatile.(bool); !ok {
			return false
		}
	}
	if bounds, found := source["bounds"]; found && !validSourceBounds(bounds) {
		return false
	}
	if promote, found := source["promoteId"]; found && !validPromoteID(promote) {
		return false
	}
	return true
}

func validOptionalZoomRange(value map[string]any) bool {
	minimum, minimumSet, minimumOK := optionalJSONNumber(value, "minzoom")
	maximum, maximumSet, maximumOK := optionalJSONNumber(value, "maxzoom")
	if !minimumOK || !maximumOK || (minimumSet && (minimum < 0 || minimum > 24)) || (maximumSet && (maximum < 0 || maximum > 24)) {
		return false
	}
	return !minimumSet || !maximumSet || minimum <= maximum
}

func optionalJSONNumber(value map[string]any, key string) (float64, bool, bool) {
	raw, found := value[key]
	if !found {
		return 0, false, true
	}
	number, ok := raw.(json.Number)
	if !ok {
		return 0, true, false
	}
	parsed, err := number.Float64()
	return parsed, true, err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0)
}

func optionalObject(value map[string]any, key string) bool {
	raw, found := value[key]
	if !found {
		return true
	}
	_, ok := raw.(map[string]any)
	return ok
}

func validSourceBounds(value any) bool {
	bounds, ok := value.([]any)
	if !ok || len(bounds) != 4 {
		return false
	}
	values := [4]float64{}
	for index, raw := range bounds {
		number, ok := raw.(json.Number)
		if !ok {
			return false
		}
		parsed, err := number.Float64()
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return false
		}
		values[index] = parsed
	}
	return values[0] >= -180 && values[0] <= 180 && values[2] >= -180 && values[2] <= 180 && values[1] >= -90 && values[1] <= 90 && values[3] >= -90 && values[3] <= 90 && values[0] < values[2] && values[1] < values[3]
}

func validPromoteID(value any) bool {
	if text, ok := value.(string); ok {
		return text != ""
	}
	items, ok := value.(map[string]any)
	if !ok || len(items) == 0 {
		return false
	}
	for sourceLayer, raw := range items {
		text, ok := raw.(string)
		if sourceLayer == "" || !ok || text == "" {
			return false
		}
	}
	return true
}

func isStyleVersionEight(value any) bool {
	number, ok := value.(json.Number)
	if !ok {
		return false
	}
	rational, ok := new(big.Rat).SetString(number.String())
	return ok && rational.Cmp(big.NewRat(8, 1)) == 0
}

func sourceString(source map[string]any, key string) string {
	value, _ := source[key].(string)
	return value
}

func (validator *Validator) validateTileJSON(value any) string {
	tileJSON, ok := value.(map[string]any)
	if !ok || tileJSON == nil {
		return "content"
	}
	return validator.validateTiles(tileJSON["tiles"])
}

func (validator *Validator) validateTiles(value any) string {
	tiles, ok := value.([]any)
	if !ok || len(tiles) == 0 {
		return "content"
	}
	for _, item := range tiles {
		tile, ok := item.(string)
		if !ok {
			return "content"
		}
		if _, ok := validator.sameOriginResourceURL(tile, tileTemplatePlaceholders); !ok {
			return "policy"
		}
	}
	return ""
}

func (validator *Validator) validateGlyphs(value any) string {
	if value == nil {
		return ""
	}
	glyphs, ok := value.(string)
	if !ok {
		return "content"
	}
	if _, ok := validator.sameOriginResourceURL(glyphs, glyphTemplatePlaceholders); !ok {
		return "policy"
	}
	return ""
}

func (validator *Validator) validateSprite(value any) string {
	if value == nil {
		return ""
	}
	if sprite, ok := value.(string); ok {
		if _, valid := validator.sameOriginResourceURL(sprite, noTemplatePlaceholders); !valid {
			return "policy"
		}
		return ""
	}
	sprites, ok := value.([]any)
	if !ok || len(sprites) == 0 {
		return "content"
	}
	ids := make(map[string]struct{}, len(sprites))
	resources := make(map[string]struct{}, len(sprites))
	for _, item := range sprites {
		sprite, ok := item.(map[string]any)
		if !ok || sprite == nil || len(sprite) != 2 {
			return "content"
		}
		id, idOK := sprite["id"].(string)
		resource, urlOK := sprite["url"].(string)
		if !idOK || id == "" || len(id) > maximumSpriteIDBytes || !utf8.ValidString(id) || containsResourceControl(id) || !urlOK {
			return "content"
		}
		parsed, valid := validator.sameOriginResourceURL(resource, noTemplatePlaceholders)
		if !valid {
			return "policy"
		}
		if _, duplicate := ids[id]; duplicate {
			return "content"
		}
		if _, duplicate := resources[parsed.String()]; duplicate {
			return "content"
		}
		ids[id] = struct{}{}
		resources[parsed.String()] = struct{}{}
	}
	return ""
}

type placeholderRule func(string) bool

func noTemplatePlaceholders(value string) bool {
	return !strings.Contains(value, "{") && !strings.Contains(value, "}")
}

func tileTemplatePlaceholders(value string) bool {
	return validPlaceholders(value, map[string]bool{"z": true, "x": true, "y": true, "ratio": true, "quadkey": true, "prefix": true, "bbox-epsg-3857": true}, false)
}

func glyphTemplatePlaceholders(value string) bool {
	return validPlaceholders(value, map[string]bool{"fontstack": true, "range": true}, true)
}

func validPlaceholders(value string, allowed map[string]bool, required bool) bool {
	seen := map[string]bool{}
	for remaining := value; ; {
		start := strings.IndexByte(remaining, '{')
		end := strings.IndexByte(remaining, '}')
		if start < 0 && end < 0 {
			break
		}
		if start < 0 || end < 0 || end < start {
			return false
		}
		name := remaining[start+1 : end]
		if !allowed[name] || seen[name] {
			return false
		}
		seen[name] = true
		remaining = remaining[end+1:]
	}
	if !required {
		return true
	}
	return len(seen) == len(allowed)
}

func (validator *Validator) styleURL(stylePath string) (*url.URL, bool) {
	if validator == nil || validator.publicURL == nil || !strings.HasPrefix(stylePath, "/") {
		return nil, false
	}
	style := *validator.publicURL
	style.Path = stylePath
	style.RawPath = ""
	style.RawQuery = ""
	style.Fragment = ""
	return validator.sameOriginResourceURL(style.String(), noTemplatePlaceholders)
}

func (validator *Validator) sameOriginResourceURL(raw string, placeholders placeholderRule) (*url.URL, bool) {
	if validator == nil || validator.publicURL == nil || raw == "" || len(raw) > maximumResourceURLBytes || containsResourceControl(raw) {
		return nil, false
	}
	// url.URL.String percent-encodes braces, so validate MapLibre template
	// tokens against the exact style text before parsing/canonicalization.
	if placeholders != nil && !placeholders(raw) {
		return nil, false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || !parsed.IsAbs() || parsed.User != nil || parsed.Fragment != "" || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || (parsed.Port() != "" && !validPort(parsed.Port())) {
		return nil, false
	}
	if !sameValidatorOrigin(validator.publicURL, parsed) {
		return nil, false
	}
	return parsed, true
}

func parseValidatorOrigin(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > maximumResourceURLBytes || containsResourceControl(raw) {
		return nil, false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || !parsed.IsAbs() || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, false
	}
	if _, ok := normalizedHostname(parsed); !ok || parsed.Port() != "" && !validPort(parsed.Port()) {
		return nil, false
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = normalizedURLHost(parsed)
	parsed.Path = ""
	return parsed, true
}

func sameValidatorOrigin(expected, actual *url.URL) bool {
	if expected == nil || actual == nil || !strings.EqualFold(expected.Scheme, actual.Scheme) || expected.User != nil || actual.User != nil {
		return false
	}
	expectedHost, expectedOK := normalizedHostname(expected)
	actualHost, actualOK := normalizedHostname(actual)
	return expectedOK && actualOK && expectedHost == actualHost && effectivePort(expected) == effectivePort(actual)
}

func normalizedHostname(value *url.URL) (string, bool) {
	if value == nil || value.Hostname() == "" {
		return "", false
	}
	host := strings.ToLower(value.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), true
	}
	canonical, err := idna.Lookup.ToASCII(host)
	if err != nil || canonical == "" {
		return "", false
	}
	return strings.ToLower(canonical), true
}

func normalizedURLHost(value *url.URL) string {
	host, _ := normalizedHostname(value)
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := value.Port(); port != "" {
		return net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	return host
}

func effectivePort(value *url.URL) string {
	if port := value.Port(); port != "" {
		return port
	}
	if strings.EqualFold(value.Scheme, "https") {
		return "443"
	}
	return "80"
}

func validPort(port string) bool {
	if port == "" {
		return false
	}
	value := 0
	for _, digit := range port {
		if digit < '0' || digit > '9' {
			return false
		}
		value = value*10 + int(digit-'0')
		if value > 65535 {
			return false
		}
	}
	return value > 0
}

func containsResourceControl(value string) bool {
	for _, character := range value {
		if character <= 0x1f || character == 0x7f {
			return true
		}
	}
	return false
}

func (validator *Validator) originKey() string {
	if validator == nil || validator.publicURL == nil {
		return ""
	}
	host, ok := normalizedHostname(validator.publicURL)
	if !ok {
		return ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%s", strings.ToLower(validator.publicURL.Scheme), host, effectivePort(validator.publicURL))
}
