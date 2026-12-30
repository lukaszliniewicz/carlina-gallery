package photochanges

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Change is one change of photos, as in the body of a request: an object with
// what is to change as its only key. Three kinds have a second key that only
// comes from the undo of a Result.
type Change struct {
	name string
	// asked is the change without the second key.
	asked json.RawMessage
	kind  kind
}

// Name is the key of the change, for example "add_tags".
func (change Change) Name() string { return change.name }

// KnownTagsOnly keeps the change from making new tags.
func (change Change) KnownTagsOnly() {
	if tagging, ok := change.kind.(*addTags); ok {
		tagging.knownOnly = true
	}
}

// Parse reads a change. What is wrong with it is a photolist.InputError.
func Parse(text []byte) (Change, error) {
	var given map[string]json.RawMessage
	if json.Unmarshal(text, &given) != nil {
		return Change{}, photolist.InputError(`"change" is an object with what to change`)
	}
	var change Change
	for name := range given {
		if !slices.Contains([]string{"as_before", "instead_of", "positions", "cover"}, name) {
			if change.name != "" {
				return Change{}, photolist.InputError("one change at a time")
			}
			change.name = name
		}
	}
	var err error
	if change.kind, err = parse(change.name, given); err != nil {
		return Change{}, err
	}
	change.asked, err = json.Marshal(map[string]json.RawMessage{change.name: given[change.name]})
	return change, err
}

func parse(name string, given map[string]json.RawMessage) (kind, error) {
	value := given[name]
	extra := map[string]any{}
	var parsed kind
	var target any
	switch name {
	case "favourite":
		mark := &favourite{}
		parsed, target = mark, &mark.on
	case "rating":
		mark := &rating{}
		parsed, target = mark, &mark.stars
	case "add_tags":
		tagging := &addTags{}
		parsed, target, extra["as_before"], extra["instead_of"] = tagging, &tagging.names, &tagging.asBefore, &tagging.insteadOf
	case "remove_tags":
		tagging := &removeTags{}
		parsed, target = tagging, &tagging.names
	case "add_to_album":
		adding := &addToAlbum{}
		parsed, target, extra["positions"], extra["cover"] = adding, &adding.album, &adding.positions, &adding.cover
	case "remove_from_album":
		removing := &removeFromAlbum{}
		parsed, target = removing, &removing.album
	case "taken":
		dating := &taken{}
		parsed, target = dating, dating
	case "location":
		placing := &location{}
		parsed, target = placing, placing
	case descriptions.Caption, descriptions.Text, descriptions.Landmarks:
		writing := &correction{detail: name}
		parsed, target = writing, writing
	case "trash", "restore":
		moving := &move{restore: name == "restore"}
		parsed, target = moving, &moving.yes
	case "move":
		moving := &filing{}
		parsed, target = moving, &moving.into
	case "rename":
		moving := &filing{}
		parsed, target = moving, &moving.called
	default:
		return nil, photolist.InputError(fmt.Sprintf("there is no change %.40q", name))
	}
	wrong := photolist.InputError(fmt.Sprintf("the change %q does not have the right form", name))
	nullable := slices.Contains([]string{"rating", "taken", "location", "caption", "text", "landmarks"}, name)
	if !nullable && string(value) == "null" {
		return nil, wrong
	}
	if err := strict(value, target); err != nil {
		if _, explained := errors.AsType[photolist.InputError](err); explained {
			return nil, err
		}
		return nil, wrong
	}
	for field, value := range given {
		if field == name {
			continue
		}
		if target, belongs := extra[field]; !belongs || strict(value, target) != nil {
			return nil, wrong
		}
	}
	if checked, ok := parsed.(interface{ check() error }); ok {
		return parsed, checked.check()
	}
	return parsed, nil
}

func strict(value []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func (mark *rating) check() error {
	if mark.stars != nil && (*mark.stars < 1 || *mark.stars > 5) {
		return photolist.InputError("a rating has one to five stars, or null for none")
	}
	return nil
}

func (moving *move) check() error {
	if !moving.yes {
		return photolist.InputError(`"trash" and "restore" are always true`)
	}
	return nil
}

const (
	maximumTags = 50
	// maximumTagName is in letters, as for a new tag.
	maximumTagName = 160
)

func checkTags(names []string) error {
	if len(names) == 0 || len(names) > maximumTags {
		return photolist.InputError(fmt.Sprintf("between one and %d tags at a time", maximumTags))
	}
	if slices.ContainsFunc(names, func(name string) bool { return utf8.RuneCountInString(name) > maximumTagName }) {
		return photolist.InputError(fmt.Sprintf("the name of a tag has at most %d letters", maximumTagName))
	}
	return nil
}

func (tagging *addTags) check() error {
	return checkTags(append(slices.Clone(tagging.names), tagging.asBefore...))
}

func (tagging *removeTags) check() error { return checkTags(tagging.names) }

func (adding *addToAlbum) check() error {
	if adding.cover != "" && !isID(adding.cover) {
		return photolist.InputError("the cover has no valid ID")
	}
	return nil
}

func (dating *taken) UnmarshalJSON(text []byte) error {
	var given *struct {
		At           *string `json:"at"`
		Offset       *int16  `json:"offset"`
		ShiftMinutes *int    `json:"shift_minutes"`
	}
	if err := strict(text, &given); err != nil || given == nil {
		return err
	}
	if (given.At == nil) == (given.ShiftMinutes == nil) || given.Offset != nil && given.At == nil {
		return photolist.InputError("a date, or by how much to shift it")
	}
	if given.ShiftMinutes != nil {
		if minutes := *given.ShiftMinutes; minutes == 0 || minutes < -maximumShift || minutes > maximumShift {
			return photolist.InputError("a date can be shifted by some minutes, and by at most 200 years")
		}
		dating.shift = time.Duration(*given.ShiftMinutes) * time.Minute
		return nil
	}
	dating.offset = given.Offset
	for _, form := range []string{dayForm, minuteForm, secondForm} {
		if at, err := time.Parse(form, *given.At); err == nil {
			dating.at, dating.dayOnly = &at, form == dayForm
			return nil
		}
	}
	return photolist.InputError("a date is written like 2024-07-19 or 2024-07-19T14:03")
}

// maximumShift is in minutes.
const maximumShift = 200 * 366 * 24 * 60

func (dating *taken) check() error {
	switch {
	case dating.at != nil && !validDate(*dating.at):
		return photolist.InputError("a photo is from 1800 at the earliest")
	case dating.offset != nil && (*dating.offset < -840 || *dating.offset > 840):
		return photolist.InputError("the offset from UTC is given in minutes, at most 840")
	}
	return nil
}

func (placing *location) UnmarshalJSON(text []byte) error {
	var given *struct {
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
		Place     *int     `json:"place"`
		None      bool     `json:"none"`
	}
	if err := strict(text, &given); err != nil || given == nil {
		return err
	}
	switch {
	case given.Place != nil && given.Latitude == nil && given.Longitude == nil && !given.None:
		if placing.place = *given.Place; placing.place == 0 {
			return errNoTown
		}
	case given.None && given.Place == nil && given.Latitude == nil && given.Longitude == nil:
		placing.none = true
	case given.Latitude != nil && given.Longitude != nil && given.Place == nil && !given.None:
		if !(*given.Latitude >= -90 && *given.Latitude <= 90 && *given.Longitude >= -180 && *given.Longitude <= 180) {
			return photolist.InputError("this position is not on the Earth")
		}
		placing.point = &point{*given.Latitude, *given.Longitude}
	default:
		return photolist.InputError("a position, a place or none")
	}
	return nil
}
