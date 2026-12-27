package tags

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var (
	uuidPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	hexPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	slugPattern      = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+){0,15}$`)
)

const (
	maximumTaxonomyNodes = 512
	maximumTaxonomyDepth = 8
	maximumUserTags      = 64
	maximumHistory       = 50
	maximumIdempotency   = 512
)

func normalizeUUID(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !uuidPattern.MatchString(value) {
		return "", ErrInvalidInput
	}
	return value, nil
}

func normalizeActor(actor Actor, requireRequest bool) (Actor, error) {
	var err error
	if actor.UserID, err = normalizeUUID(actor.UserID); err != nil {
		return Actor{}, err
	}
	if actor.SessionID, err = normalizeUUID(actor.SessionID); err != nil {
		return Actor{}, err
	}
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = strings.TrimSpace(actor.RequestID)
	if !hexPattern.MatchString(actor.CSRFHash) || (requireRequest && !requestIDPattern.MatchString(actor.RequestID)) {
		return Actor{}, ErrInvalidInput
	}
	return actor, nil
}

func normalizeIdempotency(value string) (string, error) {
	if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", ErrInvalidInput
	}
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maximumIdempotency {
		return "", ErrInvalidInput
	}
	return value, nil
}

func normalizeLabel(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", ErrInvalidInput
	}
	value = strings.TrimSpace(value)
	if value == "" || value != norm.NFC.String(value) || utf8.RuneCountInString(value) > 160 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", ErrInvalidInput
	}
	return value, nil
}

// slugForLabel creates a deliberately narrow ASCII navigation key. Labels are
// retained separately and never coerced into a surprising browser value.
func slugForLabel(label string) (string, error) {
	label, err := normalizeLabel(label)
	if err != nil {
		return "", err
	}
	var builder strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(label) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			builder.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			builder.WriteByte('-')
			lastDash = true
		}
	}
	result := strings.Trim(builder.String(), "-")
	if !slugPattern.MatchString(result) || len(result) > 80 {
		return "", ErrInvalidInput
	}
	return result, nil
}

func canonicalNodeIDs(values []string) ([]string, error) {
	if len(values) > maximumUserTags {
		return nil, ErrInvalidInput
	}
	result := make([]string, len(values))
	for index, value := range values {
		var err error
		if result[index], err = normalizeUUID(value); err != nil {
			return nil, err
		}
	}
	sort.Strings(result)
	for index := 1; index < len(result); index++ {
		if result[index] == result[index-1] {
			return nil, ErrInvalidInput
		}
	}
	return result, nil
}

func taxonomyDigest(input TaxonomyInput) string {
	value := fmt.Sprintf("library=%s\x00generation=%d\x00operation=%s\x00node=%s\x00parent=%s\x00label=%s\x00restore=%s", input.LibraryID, input.ExpectedGeneration, input.Operation, input.NodeID, input.ParentNodeID, input.Label, input.RestoreVersionID)
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func tagDigest(input UserTagInput) string {
	value := fmt.Sprintf("asset=%s\x00revision=%s\x00generation=%d\x00taxonomy_generation=%d\x00operation=%s\x00nodes=%s\x00restore=%s", input.AssetID, input.RevisionID, input.ExpectedGeneration, input.ExpectedTaxonomyGeneration, input.Operation, strings.Join(input.NodeIDs, ","), input.RestoreRevisionID)
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validateTree(nodes []TaxonomyNode) error {
	if len(nodes) < 5 || len(nodes) > maximumTaxonomyNodes {
		return ErrInvalidInput
	}
	byID := make(map[string]TaxonomyNode, len(nodes))
	children := make(map[string][]string, len(nodes))
	roots := 0
	for _, node := range nodes {
		if _, err := normalizeUUID(node.ID); err != nil || node.Cardinality != "single" && node.Cardinality != "multiple" {
			return ErrInvalidInput
		}
		if _, exists := byID[node.ID]; exists {
			return ErrInvalidInput
		}
		if _, err := normalizeLabel(node.Label); err != nil || !slugPattern.MatchString(node.Slug) {
			return ErrInvalidInput
		}
		byID[node.ID] = node
	}
	activeSlugs := map[string]struct{}{}
	for _, node := range nodes {
		if node.ParentID == "" {
			roots++
		} else {
			if _, exists := byID[node.ParentID]; !exists || node.ParentID == node.ID {
				return ErrInvalidInput
			}
			children[node.ParentID] = append(children[node.ParentID], node.ID)
		}
		if !node.Deprecated {
			key := node.ParentID + "\x00" + strings.ToLower(norm.NFC.String(node.Slug))
			if _, exists := activeSlugs[key]; exists {
				return ErrInvalidInput
			}
			activeSlugs[key] = struct{}{}
		}
	}
	if roots != 5 {
		return ErrInvalidInput
	}
	for _, node := range nodes {
		seen := map[string]struct{}{node.ID: {}}
		depth := 1
		for parent := node.ParentID; parent != ""; {
			if _, exists := seen[parent]; exists {
				return ErrInvalidInput
			}
			seen[parent] = struct{}{}
			parent = byID[parent].ParentID
			depth++
			if depth > maximumTaxonomyDepth {
				return ErrInvalidInput
			}
		}
	}
	return nil
}

// Stable taxonomy nodes retain their facet cardinality forever. Moving a
// subtree across facets is allowed only when its existing cardinality already
// matches the destination; this keeps all prior accepted tag assertions
// meaningful without rewriting history.
func validateStableCardinalityTransition(previous, next []TaxonomyNode) error {
	prior := make(map[string]string, len(previous))
	for _, node := range previous {
		prior[node.ID] = node.Cardinality
	}
	for _, node := range next {
		if cardinality, exists := prior[node.ID]; exists && cardinality != node.Cardinality {
			return ErrInvalidInput
		}
	}
	return nil
}
