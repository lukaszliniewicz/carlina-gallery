// Package mapsettings keeps the map that an administrator chose.
package mapsettings

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	topic             = "map"
	maxStyleURLLength = 2048
)

// ErrInvalidStyle means that a browser could not load a map style from the address.
var ErrInvalidStyle = errors.New("the map style address is not valid")

// A map server ends up in the content security policy, where other characters
// could change what the policy allows.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)

// Map is the map that an administrator chose. A MapLibre style names the tiles,
// fonts and icons of the map, and the credits it has to show.
type Map struct {
	// StyleURL is a full address, or a path on the gallery's own server. It is
	// empty when there is no map.
	StyleURL string `json:"style_url"`
}

// Validate reports whether a browser can load the style from this address.
func (chosen Map) Validate() error {
	if chosen.StyleURL == "" {
		return nil
	}
	if len(chosen.StyleURL) > maxStyleURLLength || strings.ContainsAny(chosen.StyleURL, "\\ \t\r\n") {
		return ErrInvalidStyle
	}
	parsed, err := url.Parse(chosen.StyleURL)
	if err != nil || parsed.User != nil || parsed.Fragment != "" {
		return ErrInvalidStyle
	}
	if parsed.Scheme == "" && parsed.Host == "" && strings.HasPrefix(chosen.StyleURL, "/") && !strings.HasPrefix(chosen.StyleURL, "//") {
		return nil
	}
	if (parsed.Scheme != "https" && parsed.Scheme != "http") || !hostPattern.MatchString(parsed.Host) {
		return ErrInvalidStyle
	}
	if port := parsed.Port(); port != "" {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return ErrInvalidStyle
		}
	}
	return nil
}

// Origin returns the server that a browser has to reach for this map. It is
// empty when there is no map or the gallery serves it itself.
func (chosen Map) Origin() string {
	if chosen.StyleURL == "" || strings.HasPrefix(chosen.StyleURL, "/") || chosen.Validate() != nil {
		return ""
	}
	parsed, err := url.Parse(chosen.StyleURL)
	if err != nil {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

// Service reads and saves the chosen map.
type Service struct {
	records *settings.Records
}

func New(records *settings.Records) *Service {
	return &Service{records: records}
}

func (service *Service) Map(ctx context.Context) (Map, error) {
	var chosen Map
	err := service.records.Read(ctx, topic, &chosen)
	return chosen, err
}

func (service *Service) SaveMap(ctx context.Context, actor settings.Actor, chosen Map) error {
	if err := chosen.Validate(); err != nil {
		return err
	}
	return service.records.Write(ctx, actor, topic, chosen)
}
