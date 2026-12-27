package analysis

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

const maxJSONDepth = 16

var componentOrder = []Component{Tags, Caption, OCR, Landmarks}

func ValidUUID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for index, char := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return value[14] >= '1' && value[14] <= '8' &&
		(value[19] == '8' || value[19] == '9' || value[19] == 'a' || value[19] == 'b')
}

func ValidDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func ValidKey(value string) bool {
	if len(value) < 1 || len(value) > 100 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '.' || char == '_' || char == ':' || char == '-' {
			continue
		}
		return false
	}
	return true
}

func ActorForToken(token string) (Actor, error) {
	if len(token) != 43 {
		return Actor{}, ErrInvalidInput
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		return Actor{}, ErrInvalidInput
	}
	digest := sha256.Sum256(decoded)
	return Actor{TokenHash: hex.EncodeToString(digest[:])}, nil
}

func NewToken() (raw, hash string, err error) {
	secret := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		return "", "", ErrInvalidInput
	}
	raw = base64.RawURLEncoding.EncodeToString(secret)
	digest := sha256.Sum256(secret)
	return raw, hex.EncodeToString(digest[:]), nil
}

func CanonicalDigest(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", ErrInvalidInput
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// DecodeStrict accepts one bounded JSON value, rejecting duplicate keys at any
// depth before applying encoding/json's unknown-struct-field checks.
func DecodeStrict(data []byte, destination any) error {
	if int64(len(data)) > MaxRequestBytes || !utf8.Valid(data) || destination == nil {
		return ErrInvalidInput
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := scanJSONValue(decoder, 0); err != nil {
		return ErrInvalidInput
	}
	if _, err := decoder.Token(); err != io.EOF {
		return ErrInvalidInput
	}
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.UseNumber()
	strict.DisallowUnknownFields()
	if err := strict.Decode(destination); err != nil {
		return ErrInvalidInput
	}
	return nil
}

func scanJSONValue(decoder *json.Decoder, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= maxJSONDepth {
		return ErrInvalidInput
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return ErrInvalidInput
			}
			if _, duplicate := seen[key]; duplicate {
				return ErrInvalidInput
			}
			seen[key] = struct{}{}
			if err := scanJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return ErrInvalidInput
		}
	case '[':
		for decoder.More() {
			if err := scanJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return ErrInvalidInput
		}
	default:
		return ErrInvalidInput
	}
	return nil
}

func NormalizeAccess(input AccessSpec) (AccessSpec, error) {
	if !input.ApproveExternal || !ValidUUID(input.LibraryID) {
		return AccessSpec{}, ErrInvalidInput
	}
	input.Destination = strings.TrimSpace(input.Destination)
	if !validText(input.Destination, 1, 128, true) {
		return AccessSpec{}, ErrInvalidInput
	}
	if input.Picture == "" {
		input.Picture = media.PreviewMedium
	}
	if !validPicture(input.Picture) {
		return AccessSpec{}, ErrInvalidInput
	}
	if input.ExpiresInSeconds == 0 {
		input.ExpiresInSeconds = 86400
	}
	if input.ExpiresInSeconds < 300 || input.ExpiresInSeconds > 604800 {
		return AccessSpec{}, ErrInvalidInput
	}
	if len(input.SourceBindingIDs) > 64 {
		return AccessSpec{}, ErrInvalidInput
	}
	seen := make(map[string]struct{}, len(input.SourceBindingIDs))
	bindings := append([]string(nil), input.SourceBindingIDs...)
	for _, id := range bindings {
		if !ValidUUID(id) {
			return AccessSpec{}, ErrInvalidInput
		}
		if _, duplicate := seen[id]; duplicate {
			return AccessSpec{}, ErrInvalidInput
		}
		seen[id] = struct{}{}
	}
	if !input.AllowManaged && len(bindings) == 0 {
		return AccessSpec{}, ErrInvalidInput
	}
	input.SourceBindingIDs = bindings
	return input, nil
}

func NormalizeRun(input CreateRunInput) (CreateRunInput, error) {
	if !ValidKey(input.RequestKey) || len(input.AssetIDs) < 1 || len(input.AssetIDs) > MaxRunItems {
		return CreateRunInput{}, ErrInvalidInput
	}
	seenAssets := make(map[string]struct{}, len(input.AssetIDs))
	assets := append([]string(nil), input.AssetIDs...)
	for _, id := range assets {
		if !ValidUUID(id) {
			return CreateRunInput{}, ErrInvalidInput
		}
		if _, duplicate := seenAssets[id]; duplicate {
			return CreateRunInput{}, ErrInvalidInput
		}
		seenAssets[id] = struct{}{}
	}
	input.AssetIDs = assets

	input.Model = strings.TrimSpace(input.Model)
	if !validText(input.Model, 1, 128, true) || !validText(input.Instructions, 0, 4096, false) {
		return CreateRunInput{}, ErrInvalidInput
	}
	components, err := normalizeComponents(input.Components)
	if err != nil {
		return CreateRunInput{}, err
	}
	input.Components = components
	if input.BatchSize == 0 {
		input.BatchSize = 4
	}
	if input.BatchSize < 1 || input.BatchSize > MaxBatchItems {
		return CreateRunInput{}, ErrInvalidInput
	}
	if input.MaxInFlight == 0 {
		input.MaxInFlight = 1
	}
	if input.MaxInFlight < 1 || input.MaxInFlight > MaxInFlight {
		return CreateRunInput{}, ErrInvalidInput
	}
	if input.LeaseSeconds == 0 {
		input.LeaseSeconds = 300
	}
	if input.LeaseSeconds < 30 || input.LeaseSeconds > 900 {
		return CreateRunInput{}, ErrInvalidInput
	}
	return input, nil
}

func normalizeComponents(selected []Component) ([]Component, error) {
	if len(selected) == 0 {
		return append([]Component(nil), componentOrder...), nil
	}
	seen := make(map[Component]struct{}, len(selected))
	for _, component := range selected {
		if !isKnownComponent(component) {
			return nil, ErrInvalidInput
		}
		if _, duplicate := seen[component]; duplicate {
			return nil, ErrInvalidInput
		}
		seen[component] = struct{}{}
	}
	canonical := make([]Component, 0, len(selected))
	for _, component := range componentOrder {
		if _, ok := seen[component]; ok {
			canonical = append(canonical, component)
		}
	}
	return canonical, nil
}

func isKnownComponent(component Component) bool {
	for _, known := range componentOrder {
		if component == known {
			return true
		}
	}
	return false
}

// ValidCaption says whether a person can write this about a photo.
func ValidCaption(text string) bool { return validText(text, 0, MaxCaptionRunes, false) }

func validText(value string, minimum, maximum int, singleLine bool) bool {
	if !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
		return false
	}
	runes := utf8.RuneCountInString(value)
	if runes < minimum || runes > maximum {
		return false
	}
	if singleLine {
		for _, char := range value {
			if char == '\r' || char == '\n' || char == '\u0085' || char == '\u2028' || char == '\u2029' {
				return false
			}
		}
	}
	return true
}

func comparisonName(value string) string {
	canonical := norm.NFC.String(strings.TrimSpace(value))
	return norm.NFC.String(cases.Fold().String(canonical))
}

func ValidateReview(input ReviewInput) (ReviewInput, error) {
	if !ValidUUID(input.AssetID) || !ValidUUID(input.RevisionID) || input.ExpectedGeneration < 0 || !ValidKey(input.RequestKey) ||
		len(input.BlockedNodeIDs) > 1024 || len(input.BlockedLandmarkNames) > 64 {
		return ReviewInput{}, ErrInvalidInput
	}
	seenNodeIDs := make(map[string]struct{}, len(input.BlockedNodeIDs))
	input.BlockedNodeIDs = append([]string(nil), input.BlockedNodeIDs...)
	for _, id := range input.BlockedNodeIDs {
		if !ValidUUID(id) {
			return ReviewInput{}, ErrInvalidInput
		}
		if _, duplicate := seenNodeIDs[id]; duplicate {
			return ReviewInput{}, ErrInvalidInput
		}
		seenNodeIDs[id] = struct{}{}
	}
	input.BlockedLandmarkNames = append([]string(nil), input.BlockedLandmarkNames...)
	for index, name := range input.BlockedLandmarkNames {
		name = norm.NFC.String(strings.TrimSpace(name))
		if !validText(name, 1, 128, true) {
			return ReviewInput{}, ErrInvalidInput
		}
		input.BlockedLandmarkNames[index] = name
	}
	if input.CaptionOverride != nil {
		if !ValidCaption(*input.CaptionOverride) {
			return ReviewInput{}, ErrInvalidInput
		}
		value := *input.CaptionOverride
		input.CaptionOverride = &value
	}
	if input.TextOverride != nil {
		if !validText(*input.TextOverride, 0, MaxTextRunes, false) {
			return ReviewInput{}, ErrInvalidInput
		}
		value := *input.TextOverride
		input.TextOverride = &value
	}
	if input.LandmarkOverride != nil {
		if len(*input.LandmarkOverride) > 8 {
			return ReviewInput{}, ErrInvalidInput
		}
		names := append([]string{}, (*input.LandmarkOverride)...)
		for index, name := range names {
			name = norm.NFC.String(strings.TrimSpace(name))
			if !validText(name, 1, 128, true) {
				return ReviewInput{}, ErrInvalidInput
			}
			names[index] = name
		}
		input.LandmarkOverride = &names
	}
	return input, nil
}

func validOptionalConfidence(value *float64) bool {
	return value == nil || (!math.IsNaN(*value) && !math.IsInf(*value, 0) && *value >= 0 && *value <= 1)
}

func ValidateComponents(input map[Component]json.RawMessage, manifest Manifest) (map[Component]ComponentResult, error) {
	if componentMapBytes(input) > MaxRequestBytes {
		return nil, ErrInvalidInput
	}
	nodes, err := indexManifestNodes(manifest.Nodes)
	if err != nil {
		return nil, err
	}
	enabled := make(map[Component]struct{}, len(manifest.Components))
	for _, component := range manifest.Components {
		if !isKnownComponent(component) {
			return nil, ErrInvalidInput
		}
		if _, duplicate := enabled[component]; duplicate {
			return nil, ErrInvalidInput
		}
		enabled[component] = struct{}{}
	}
	for component := range input {
		if _, ok := enabled[component]; !ok {
			return nil, ErrInvalidInput
		}
	}
	results := make(map[Component]ComponentResult, len(enabled))
	for _, component := range manifest.Components {
		raw, present := input[component]
		if !present {
			results[component] = failedComponent("missing_component")
			continue
		}
		result, err := validateComponent(component, raw, nodes)
		if err != nil {
			results[component] = failedComponent("invalid_component")
			continue
		}
		results[component] = result
	}
	return results, nil
}

func componentMapBytes(components map[Component]json.RawMessage) int64 {
	size := int64(2) // Object braces.
	first := true
	for component, raw := range components {
		if !first {
			size++
		}
		first = false
		keyBytes := int64(len(strconv.Quote(string(component))))
		valueBytes := int64(len(raw))
		if valueBytes == 0 {
			valueBytes = 4 // A nil RawMessage is represented as JSON null.
		}
		part := keyBytes + 1 + valueBytes // Quoted key, colon and raw JSON value.
		if part > MaxRequestBytes || size > MaxRequestBytes-part {
			return MaxRequestBytes + 1
		}
		size += part
	}
	return size
}

func failedComponent(code string) ComponentResult {
	return ComponentResult{Status: "failed", Source: "model", Code: code}
}

func validateComponent(component Component, raw json.RawMessage, nodes map[string]Node) (ComponentResult, error) {
	if len(raw) == 0 || int64(len(raw)) > MaxRequestBytes {
		return ComponentResult{}, ErrInvalidInput
	}
	fields, status, err := componentObject(raw)
	if err != nil {
		return ComponentResult{}, err
	}
	if status == "failed" || status == "not_assessed" {
		if len(fields) != 1 {
			return ComponentResult{}, ErrInvalidInput
		}
		code := status
		if status == "failed" {
			code = "executor_failed"
		}
		return failedComponent(code), nil
	}
	if status != "ok" {
		return ComponentResult{}, ErrInvalidInput
	}
	switch component {
	case Tags:
		if err := requiredJSONFields(fields, "status", "assertions"); err != nil {
			return ComponentResult{}, err
		}
		if err := requiredArrayItems(fields["assertions"], "node_id"); err != nil {
			return ComponentResult{}, err
		}
		if proposals, exists := fields["proposals"]; exists {
			if err := requiredArrayItems(proposals, "label"); err != nil {
				return ComponentResult{}, err
			}
		}
		var payload TagPayload
		if err := DecodeStrict(raw, &payload); err != nil {
			return ComponentResult{}, err
		}
		if err := validateProposals(&payload, nodes); err != nil {
			return ComponentResult{}, err
		}
		assertions, err := normalizeTagAssertions(payload.Assertions, nodes)
		if err != nil {
			return ComponentResult{}, err
		}
		payload.Status = "ok"
		payload.Assertions = assertions
		if payload.Assertions == nil {
			payload.Assertions = []TagAssertion{}
		}
		return componentSuccess(payload)
	case Caption:
		if err := requiredJSONFields(fields, "status", "text"); err != nil {
			return ComponentResult{}, err
		}
		var payload CaptionPayload
		if err := DecodeStrict(raw, &payload); err != nil || payload.Status != "ok" || !validText(payload.Text, 0, MaxCaptionRunes, false) {
			return ComponentResult{}, ErrInvalidInput
		}
		return componentSuccess(payload)
	case OCR:
		if err := requiredJSONFields(fields, "status", "assessment", "text", "languages", "truncated"); err != nil {
			return ComponentResult{}, err
		}
		var payload OCRPayload
		if err := DecodeStrict(raw, &payload); err != nil || payload.Status != "ok" {
			return ComponentResult{}, ErrInvalidInput
		}
		if err := normalizeOCR(&payload); err != nil {
			return ComponentResult{}, err
		}
		return componentSuccess(payload)
	case Landmarks:
		if err := requiredJSONFields(fields, "status", "candidates"); err != nil {
			return ComponentResult{}, err
		}
		if err := requiredArrayItems(fields["candidates"], "name", "context"); err != nil {
			return ComponentResult{}, err
		}
		var payload LandmarkPayload
		if err := DecodeStrict(raw, &payload); err != nil || payload.Status != "ok" {
			return ComponentResult{}, ErrInvalidInput
		}
		if err := normalizeLandmarks(&payload); err != nil {
			return ComponentResult{}, err
		}
		return componentSuccess(payload)
	default:
		return ComponentResult{}, ErrInvalidInput
	}
}

func componentObject(raw []byte) (map[string]json.RawMessage, string, error) {
	var fields map[string]json.RawMessage
	if err := DecodeStrict(raw, &fields); err != nil || fields == nil {
		return nil, "", ErrInvalidInput
	}
	statusRaw, exists := fields["status"]
	if !exists || isJSONNull(statusRaw) {
		return nil, "", ErrInvalidInput
	}
	var status string
	if err := DecodeStrict(statusRaw, &status); err != nil {
		return nil, "", ErrInvalidInput
	}
	return fields, status, nil
}

func requiredJSONFields(fields map[string]json.RawMessage, names ...string) error {
	for _, name := range names {
		value, exists := fields[name]
		if !exists || isJSONNull(value) {
			return ErrInvalidInput
		}
	}
	return nil
}

func requiredArrayItems(raw json.RawMessage, fields ...string) error {
	var values []json.RawMessage
	if err := DecodeStrict(raw, &values); err != nil || values == nil {
		return ErrInvalidInput
	}
	for _, value := range values {
		var object map[string]json.RawMessage
		if err := DecodeStrict(value, &object); err != nil || object == nil {
			return ErrInvalidInput
		}
		if err := requiredJSONFields(object, fields...); err != nil {
			return err
		}
	}
	return nil
}

func isJSONNull(raw []byte) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func componentSuccess(payload any) (ComponentResult, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return ComponentResult{}, ErrInvalidInput
	}
	return ComponentResult{Status: "ok", Source: "model", Data: data}, nil
}

func indexManifestNodes(nodes []Node) (map[string]Node, error) {
	indexed := make(map[string]Node, len(nodes))
	for _, node := range nodes {
		if !ValidUUID(node.ID) {
			return nil, ErrInvalidInput
		}
		if _, duplicate := indexed[node.ID]; duplicate {
			return nil, ErrInvalidInput
		}
		for _, ancestor := range node.Ancestors {
			if !ValidUUID(ancestor) || ancestor == node.ID {
				return nil, ErrInvalidInput
			}
		}
		indexed[node.ID] = node
	}
	return indexed, nil
}

func validateProposals(payload *TagPayload, nodes map[string]Node) error {
	if len(payload.Proposals) > 8 {
		return ErrInvalidInput
	}
	for index := range payload.Proposals {
		proposal := &payload.Proposals[index]
		if !validText(proposal.Label, 1, 64, true) || !validText(proposal.Evidence, 0, 128, false) {
			return ErrInvalidInput
		}
		proposal.Label = norm.NFC.String(strings.TrimSpace(proposal.Label))
		if !validText(proposal.Label, 1, 64, true) {
			return ErrInvalidInput
		}
		if proposal.ParentNodeID != "" {
			if _, exists := nodes[proposal.ParentNodeID]; !exists {
				return ErrInvalidInput
			}
		}
	}
	return nil
}

func normalizeTagAssertions(assertions []TagAssertion, nodes map[string]Node) ([]TagAssertion, error) {
	if len(assertions) > 64 {
		return nil, ErrInvalidInput
	}
	seen := make(map[string]struct{}, len(assertions))
	for _, assertion := range assertions {
		_, exists := nodes[assertion.NodeID]
		if !exists || !validOptionalConfidence(assertion.Confidence) || !validOptionalConfidence(assertion.Salience) {
			return nil, ErrInvalidInput
		}
		if _, duplicate := seen[assertion.NodeID]; duplicate {
			return nil, ErrInvalidInput
		}
		seen[assertion.NodeID] = struct{}{}
	}

	kept := make([]TagAssertion, 0, len(assertions))
	for index, candidate := range assertions {
		candidateNode := nodes[candidate.NodeID]
		redundant := false
		for otherIndex, other := range assertions {
			if index == otherIndex {
				continue
			}
			otherNode := nodes[other.NodeID]
			if candidateNode.Facet == otherNode.Facet && containsString(otherNode.Ancestors, candidate.NodeID) {
				redundant = true
				break
			}
		}
		if !redundant {
			kept = append(kept, candidate)
		}
	}
	mediaCount, settingCount, timeCount := 0, 0, 0
	for _, assertion := range kept {
		node := nodes[assertion.NodeID]
		if node.Facet == "media" {
			mediaCount++
		}
		switch node.Key {
		case "scene.indoor", "scene.outdoor", "scene.mixed":
			settingCount++
		case "scene.daytime", "scene.golden-hour", "scene.night":
			timeCount++
		}
	}
	if mediaCount > 1 || settingCount > 1 || timeCount > 1 {
		return nil, ErrInvalidInput
	}
	return kept, nil
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func normalizeOCR(payload *OCRPayload) error {
	if !validText(payload.Text, 0, MaxTextRunes, false) || len(payload.Languages) > 8 {
		return ErrInvalidInput
	}
	switch payload.Assessment {
	case "none_detected", "unreadable":
		if payload.Text != "" {
			return ErrInvalidInput
		}
	case "readable", "partially_readable":
		if payload.Text == "" {
			return ErrInvalidInput
		}
	default:
		return ErrInvalidInput
	}
	if payload.Assessment == "none_detected" && payload.Truncated {
		return ErrInvalidInput
	}
	if payload.Languages == nil {
		payload.Languages = []string{}
	}
	for index, tagValue := range payload.Languages {
		if !validText(tagValue, 1, 32, true) {
			return ErrInvalidInput
		}
		tag, err := language.Parse(tagValue)
		if err != nil {
			return ErrInvalidInput
		}
		payload.Languages[index] = tag.String()
	}
	return nil
}

func normalizeLandmarks(payload *LandmarkPayload) error {
	if len(payload.Candidates) > 8 {
		return ErrInvalidInput
	}
	seen := make(map[string]struct{}, len(payload.Candidates))
	for index := range payload.Candidates {
		candidate := &payload.Candidates[index]
		candidate.Name = norm.NFC.String(strings.TrimSpace(candidate.Name))
		if !validText(candidate.Name, 1, 128, true) || !validOptionalConfidence(candidate.Confidence) {
			return ErrInvalidInput
		}
		switch candidate.Context {
		case "direct", "depiction", "uncertain":
		default:
			return ErrInvalidInput
		}
		key := comparisonName(candidate.Name)
		if _, duplicate := seen[key]; duplicate {
			return ErrInvalidInput
		}
		seen[key] = struct{}{}
	}
	if payload.Candidates == nil {
		payload.Candidates = []Landmark{}
	}
	return nil
}

func ApplyReview(manifest Manifest, components map[Component]ComponentResult, review Review, userTags []UserTag) map[Component]ComponentResult {
	effective := cloneComponents(components)
	nodes, _ := indexManifestNodes(manifest.Nodes)
	blockedNodes := make(map[string]struct{}, len(review.Input.BlockedNodeIDs))
	for _, id := range review.Input.BlockedNodeIDs {
		blockedNodes[id] = struct{}{}
	}
	blockedNames := make(map[string]struct{}, len(review.Input.BlockedLandmarkNames))
	for _, name := range review.Input.BlockedLandmarkNames {
		blockedNames[comparisonName(name)] = struct{}{}
	}
	blockAllMedia := false
	for _, tag := range userTags {
		if tag.Facet == "media" {
			blockAllMedia = true
			break
		}
	}

	if result, ok := effective[Tags]; ok && result.Status == "ok" && result.Source == "model" {
		var payload TagPayload
		if DecodeStrict(result.Data, &payload) == nil && payload.Status == "ok" {
			filtered := make([]TagAssertion, 0, len(payload.Assertions))
			for _, assertion := range payload.Assertions {
				node, known := nodes[assertion.NodeID]
				if blockAllMedia && known && node.Facet == "media" {
					continue
				}
				if reviewBlocksNode(assertion.NodeID, node, known, blockedNodes) {
					continue
				}
				filtered = append(filtered, assertion)
			}
			payload.Assertions = filtered
			if payload.Assertions == nil {
				payload.Assertions = []TagAssertion{}
			}
			if data, err := json.Marshal(payload); err == nil {
				result.Data = data
				effective[Tags] = result
			}
		}
	}

	if result, ok := effective[Landmarks]; ok && result.Status == "ok" && result.Source == "model" {
		var payload LandmarkPayload
		if DecodeStrict(result.Data, &payload) == nil && payload.Status == "ok" {
			filtered := make([]Landmark, 0, len(payload.Candidates))
			for _, candidate := range payload.Candidates {
				if _, blocked := blockedNames[comparisonName(candidate.Name)]; !blocked {
					filtered = append(filtered, candidate)
				}
			}
			payload.Candidates = filtered
			if payload.Candidates == nil {
				payload.Candidates = []Landmark{}
			}
			if data, err := json.Marshal(payload); err == nil {
				result.Data = data
				effective[Landmarks] = result
			}
		}
	}

	if override := review.Input.CaptionOverride; override != nil {
		if *override == "" {
			effective[Caption] = ComponentResult{Status: "suppressed", Source: "user"}
		} else if data, err := json.Marshal(CaptionPayload{Status: "ok", Text: *override}); err == nil {
			effective[Caption] = ComponentResult{Status: "ok", Source: "user", Data: data}
		}
	}
	if override := review.Input.TextOverride; override != nil {
		if *override == "" {
			effective[OCR] = ComponentResult{Status: "suppressed", Source: "user"}
		} else {
			languages := validExistingLanguages(effective[OCR])
			payload := OCRPayload{Status: "ok", Assessment: "readable", Text: *override, Languages: languages, Truncated: false}
			if data, err := json.Marshal(payload); err == nil {
				effective[OCR] = ComponentResult{Status: "ok", Source: "user", Data: data}
			}
		}
	}
	if override := review.Input.LandmarkOverride; override != nil {
		if len(*override) == 0 {
			payload := LandmarkPayload{Status: "ok", Candidates: []Landmark{}}
			if data, err := json.Marshal(payload); err == nil {
				effective[Landmarks] = ComponentResult{Status: "ok", Source: "user", Data: data}
			}
		} else {
			candidates := make([]Landmark, 0, len(*override))
			for _, name := range *override {
				// Human-provided names carry no asserted visual relationship or confidence.
				candidates = append(candidates, Landmark{Name: name, Context: "uncertain"})
			}
			payload := LandmarkPayload{Status: "ok", Candidates: candidates}
			if data, err := json.Marshal(payload); err == nil {
				effective[Landmarks] = ComponentResult{Status: "ok", Source: "user", Data: data}
			}
		}
	}
	return effective
}

func cloneComponents(components map[Component]ComponentResult) map[Component]ComponentResult {
	cloned := make(map[Component]ComponentResult, len(components))
	for component, result := range components {
		result.Data = append(json.RawMessage(nil), result.Data...)
		cloned[component] = result
	}
	return cloned
}

func reviewBlocksNode(id string, node Node, known bool, blocked map[string]struct{}) bool {
	if _, found := blocked[id]; found {
		return true
	}
	if !known {
		return false
	}
	for _, ancestor := range node.Ancestors {
		if _, found := blocked[ancestor]; found {
			return true
		}
	}
	return false
}

func validExistingLanguages(result ComponentResult) []string {
	if result.Status != "ok" || len(result.Data) == 0 {
		return []string{}
	}
	fields, status, err := componentObject(result.Data)
	if err != nil || status != "ok" || requiredJSONFields(fields, "assessment", "text", "languages", "truncated") != nil {
		return []string{}
	}
	var payload OCRPayload
	if DecodeStrict(result.Data, &payload) != nil || payload.Status != "ok" || normalizeOCR(&payload) != nil {
		return []string{}
	}
	return append([]string{}, payload.Languages...)
}

func BuildSearchText(manifest Manifest, components map[Component]ComponentResult, userTags []UserTag) string {
	parts := make([]string, 0, 16)
	nodes, err := indexManifestNodes(manifest.Nodes)
	if err == nil {
		if result := components[Tags]; result.Status == "ok" {
			var payload TagPayload
			if DecodeStrict(result.Data, &payload) == nil && payload.Status == "ok" {
				for _, assertion := range payload.Assertions {
					if node, exists := nodes[assertion.NodeID]; exists && strings.TrimSpace(node.Label) != "" {
						parts = append(parts, node.Label)
					}
				}
			}
		}
	}
	for _, tag := range userTags {
		if strings.TrimSpace(tag.Label) != "" {
			parts = append(parts, tag.Label)
		}
	}
	if result := components[Caption]; result.Status == "ok" {
		var payload CaptionPayload
		if DecodeStrict(result.Data, &payload) == nil && payload.Status == "ok" {
			parts = append(parts, payload.Text)
		}
	}
	if result := components[OCR]; result.Status == "ok" {
		var payload OCRPayload
		if DecodeStrict(result.Data, &payload) == nil && payload.Status == "ok" {
			parts = append(parts, payload.Text)
		}
	}
	if result := components[Landmarks]; result.Status == "ok" {
		var payload LandmarkPayload
		if DecodeStrict(result.Data, &payload) == nil && payload.Status == "ok" {
			for _, candidate := range payload.Candidates {
				parts = append(parts, candidate.Name)
			}
		}
	}
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}
