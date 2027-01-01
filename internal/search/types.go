package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	ErrInvalidInput = errors.New("semantic-search input is invalid")
	ErrNotFound     = errors.New("semantic-search record was not found")
	ErrForbidden    = errors.New("semantic-search operation is forbidden")
	ErrConflict     = errors.New("semantic-search state conflicts with the request")
	// ErrNotPermitted means that the model may not get the photo, or not any
	// more. That is nobody's failure: the picture or the vector is dropped.
	ErrNotPermitted = errors.New("the model may not get this photo")
	// ErrProviderConfigChanged means that the model is no longer in use, or that
	// its provider has another address or key than when the work began.
	ErrProviderConfigChanged = errors.New("the model or its provider has changed")
	ErrEmbeddingUnavailable  = errors.New("the search model is unavailable")

	identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type ProviderKind string

const (
	ProviderVertex           ProviderKind = "vertex"
	ProviderLlamaCPP         ProviderKind = "llama_cpp"
	ProviderOpenAIMultimodal ProviderKind = "openai_multimodal"
	// ProviderOpenAICompatible only describes photos and is of no use for search.
	ProviderOpenAICompatible ProviderKind = "openai_compatible"
	// ProviderSecondLook only looks again at the results of a search.
	ProviderSecondLook ProviderKind = "second_look"
	// ProviderOwn is the model that the gallery runs itself, see package searchmodel.
	ProviderOwn ProviderKind = "own"
)

func (kind ProviderKind) valid() bool {
	return kind == ProviderVertex || kind == ProviderLlamaCPP ||
		kind == ProviderOpenAIMultimodal || kind == ProviderOpenAICompatible || kind == ProviderSecondLook || kind == ProviderOwn
}

type ProviderDefinition struct {
	RequiresDisclosure bool
	// Unready means that the provider is saved although it cannot work yet. A check says
	// when it can.
	Unready      bool
	Key          string
	Kind         ProviderKind
	DisplayName  string
	ConfigDigest string
	Capabilities json.RawMessage
}

type SpaceDefinition struct {
	ProviderKey         string
	Key                 string
	Version             int
	DisplayName         string
	ModelID             string
	ModelRevision       string
	Dimension           int
	NativeDimension     int
	AdapterContract     string
	PreprocessingDigest string
	InputRecipeKey      string
	InputFormatKey      string
	QueryInstruction    string
	DocumentInstruction string
	DefinitionDigest    string
}

// Space is a model of a connected provider. Vectors of one space can be
// compared with each other.
type Space struct {
	ID           string
	ProviderID   string
	ProviderKey  string
	ProviderKind ProviderKind
	ProviderName string
	// ProviderConfigDigest changes with the address and the key of the provider.
	ProviderConfigDigest string
	// External means that pictures may leave the house. A library has to allow it.
	External            bool
	Key                 string
	Version             int
	DisplayName         string
	ModelID             string
	ModelRevision       string
	Dimension           int
	NativeDimension     int
	Normalization       string
	Distance            string
	AdapterContract     string
	PreprocessingDigest string
	InputRecipeKey      string
	InputFormatKey      string
	QueryInstruction    string
	DocumentInstruction string
	DefinitionDigest    string
	State               string
	CreatedAt           time.Time
}

// RememberedSpace is a space that is or was connected.
type RememberedSpace struct {
	Version             int
	QueryInstruction    string
	DocumentInstruction string
	DefinitionDigest    string
}

// CheckedSpace is a connected space with the outcome of its last check.
type CheckedSpace struct {
	ID          string
	ProviderKey string
	Key         string
	Version     int
	Works       bool
	Checked     bool // false until the first check after a start
	Problem     string
}

// TextEmbedder turns a query into a vector of the given space. It refuses when
// the provider of the space has changed since the space was read.
type TextEmbedder interface {
	EmbedText(context.Context, Space, string) ([]float32, error)
}

func normalizeProviderDefinition(value ProviderDefinition) (ProviderDefinition, error) {
	if value.Kind != ProviderOwn {
		value.RequiresDisclosure = true
	}
	value.Key = strings.TrimSpace(value.Key)
	value.DisplayName = strings.TrimSpace(value.DisplayName)
	value.ConfigDigest = strings.ToLower(strings.TrimSpace(value.ConfigDigest))
	if !identifierPattern.MatchString(value.Key) || !value.Kind.valid() || value.DisplayName == "" || len([]rune(value.DisplayName)) > 200 || !digestPattern.MatchString(value.ConfigDigest) {
		return ProviderDefinition{}, ErrInvalidInput
	}
	if len(value.Capabilities) == 0 {
		value.Capabilities = json.RawMessage(`{}`)
	}
	var capabilities map[string]any
	if len(value.Capabilities) > 65_536 || json.Unmarshal(value.Capabilities, &capabilities) != nil || capabilities == nil {
		return ProviderDefinition{}, ErrInvalidInput
	}
	normalized, err := json.Marshal(capabilities)
	if err != nil {
		return ProviderDefinition{}, ErrInvalidInput
	}
	value.Capabilities = normalized
	return value, nil
}

func normalizeSpaceDefinition(value SpaceDefinition) (SpaceDefinition, error) {
	value.ProviderKey = strings.TrimSpace(value.ProviderKey)
	value.Key = strings.TrimSpace(value.Key)
	value.DisplayName = strings.TrimSpace(value.DisplayName)
	value.ModelID = strings.TrimSpace(value.ModelID)
	value.ModelRevision = strings.TrimSpace(value.ModelRevision)
	value.AdapterContract = strings.TrimSpace(value.AdapterContract)
	value.PreprocessingDigest = strings.ToLower(strings.TrimSpace(value.PreprocessingDigest))
	value.InputRecipeKey = strings.TrimSpace(value.InputRecipeKey)
	value.InputFormatKey = strings.TrimSpace(value.InputFormatKey)
	value.DefinitionDigest = strings.ToLower(strings.TrimSpace(value.DefinitionDigest))
	value.QueryInstruction = strings.TrimSpace(value.QueryInstruction)
	value.DocumentInstruction = strings.TrimSpace(value.DocumentInstruction)
	if !identifierPattern.MatchString(value.ProviderKey) || !identifierPattern.MatchString(value.Key) ||
		value.Version < 1 || value.DisplayName == "" || len([]rune(value.DisplayName)) > 200 ||
		value.ModelID == "" || len(value.ModelID) > 300 || value.ModelRevision == "" || len(value.ModelRevision) > 300 ||
		value.Dimension < 128 || value.Dimension > 4096 || value.NativeDimension < value.Dimension || value.NativeDimension > 8192 ||
		!identifierPattern.MatchString(value.AdapterContract) || !digestPattern.MatchString(value.PreprocessingDigest) ||
		!identifierPattern.MatchString(value.InputRecipeKey) || !identifierPattern.MatchString(value.InputFormatKey) ||
		!digestPattern.MatchString(value.DefinitionDigest) || len(value.QueryInstruction) > 2000 || len(value.DocumentInstruction) > 2000 {
		return SpaceDefinition{}, ErrInvalidInput
	}
	return value, nil
}

func normalizeVector(values []float32, dimension int) ([]float32, error) {
	if dimension < 1 || len(values) != dimension {
		return nil, fmt.Errorf("%w: embedding dimension mismatch", ErrInvalidInput)
	}
	result := append([]float32(nil), values...)
	var squared float64
	for _, value := range result {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, fmt.Errorf("%w: embedding contains a non-finite value", ErrInvalidInput)
		}
		squared += float64(value) * float64(value)
	}
	if squared == 0 {
		return nil, fmt.Errorf("%w: embedding has zero norm", ErrInvalidInput)
	}
	norm := float32(math.Sqrt(squared))
	for index := range result {
		result[index] /= norm
	}
	return result, nil
}

func vectorLiteral(vector []float32) string {
	buffer := make([]byte, 0, len(vector)*12)
	buffer = append(buffer, '[')
	for index, value := range vector {
		if index > 0 {
			buffer = append(buffer, ',')
		}
		buffer = strconv.AppendFloat(buffer, float64(value), 'g', -1, 32)
	}
	buffer = append(buffer, ']')
	return string(buffer)
}
