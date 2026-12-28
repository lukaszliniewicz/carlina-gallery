package tags

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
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
	maximumHistory       = 50
	maximumIdempotency   = 512
	maximumDescription   = 200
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

func normalizeDescription(value string) (string, error) {
	value = norm.NFC.String(strings.TrimSpace(value))
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > maximumDescription || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", Problem(fmt.Sprintf("a description is one line of up to %d letters", maximumDescription))
	}
	return value, nil
}

// slugFor returns a short name in ASCII that no other tag below the same parent
// has. Two active tags there cannot have the same label. id is empty for a new tag.
func slugFor(nodes []TaxonomyNode, parentID, id, label string) (string, error) {
	taken := map[string]bool{}
	for _, node := range nodes {
		if node.ParentID != parentID || node.ID == id {
			continue
		}
		if !node.Deprecated && strings.EqualFold(node.Label, label) {
			return "", Problem(fmt.Sprintf("there is a tag %q there already", node.Label))
		}
		taken[node.Slug] = true
	}
	plain := strings.ToLower(strings.Map(func(letter rune) rune {
		switch {
		case unicode.Is(unicode.Mn, letter):
			return -1
		case letter == 'ł' || letter == 'Ł':
			return 'l'
		}
		return letter
	}, norm.NFD.String(label)))
	words := strings.FieldsFunc(plain, func(letter rune) bool { return !(letter >= 'a' && letter <= 'z' || letter >= '0' && letter <= '9') })
	slug := strings.Join(words[:min(len(words), 15)], "-")
	slug = strings.Trim(slug[:min(len(slug), 70)], "-")
	if slug == "" {
		slug = "tag"
	}
	free := slug
	for number := 2; taken[free]; number++ {
		free = fmt.Sprintf("%s-%d", slug, number)
	}
	return free, nil
}

func taxonomyDigest(input TaxonomyInput) string {
	value := fmt.Sprintf("library=%s\x00generation=%d\x00operation=%s\x00node=%s\x00parent=%s\x00label=%s\x00description=%s\x00restore=%s",
		input.LibraryID, input.ExpectedGeneration, input.Operation, input.NodeID, input.ParentNodeID, input.Label, input.Description, input.RestoreVersionID)
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validateTree(nodes []TaxonomyNode) error {
	if len(nodes) > maximumTaxonomyNodes {
		return Problem(fmt.Sprintf("a library has at most %d tags, also counting those that are hidden", maximumTaxonomyNodes))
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
				return Problem(fmt.Sprintf("tags are at most %d levels deep", maximumTaxonomyDepth))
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
