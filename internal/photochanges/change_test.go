package photochanges

import (
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

func TestAChangeHasTheRightForm(t *testing.T) {
	t.Parallel()
	for _, change := range []string{
		`{"favourite":true}`, `{"rating":5}`, `{"rating":null}`, `{"add_tags":["Sea"]}`, `{"remove_tags":["Sea","Wind"]}`,
		`{"add_tags":[],"as_before":["a"]}`, `{"add_tags":["a"],"instead_of":["b"]}`, `{"add_to_album":"a"}`, `{"add_to_album":"a","positions":{"b":3},"cover":"00000000-0000-4000-8000-000000000001"}`,
		`{"remove_from_album":"a"}`, `{"taken":null}`, `{"taken":{"at":"2024-07-19"}}`, `{"taken":{"at":"2024-07-19","offset":60}}`, `{"taken":{"at":"2024-07-19T14:03","offset":-840}}`,
		`{"taken":{"at":"2024-07-19T14:03:07.123456"}}`, `{"taken":{"shift_minutes":-60}}`, `{"location":null}`, `{"location":{"latitude":0,"longitude":-180}}`,
		`{"location":{"place":3099828}}`, `{"location":{"none":true}}`, `{"caption":""}`, `{"caption":null}`,
		`{"caption":"` + strings.Repeat("a", 2046) + `\u0958"}`, `{"text":"Fish\nmarket"}`, `{"text":""}`, `{"text":null}`, `{"landmarks":["Old Lighthouse"]}`, `{"landmarks":[]}`, `{"landmarks":null}`, `{"trash":true}`, `{"restore":true}`,
	} {
		if _, err := Parse([]byte(change)); err != nil {
			t.Errorf("%s: %v", change, err)
		}
	}
	for _, change := range []string{
		``, `null`, `{}`, `[]`, `"trash"`, `{"colour":"red"}`, `{"favourite":true,"rating":3}`, `{"favourite":null}`, `{"favourite":1}`, `{"library_favourite":true}`,
		`{"rating":0}`, `{"rating":6}`, `{"rating":2.5}`, `{"add_tags":[]}`, `{"add_tags":null}`, `{"add_tags":"Sea"}`, `{"remove_tags":["Sea"],"as_before":["a"]}`,
		`{"add_to_album":null}`, `{"add_to_album":"a","cover":"b"}`, `{"as_before":["a"]}`, `{"add_tags":["Sea"],"positions":{}}`, `{"add_to_album":"a","as_before":["b"]}`,
		`{"taken":{}}`, `{"taken":{"at":null}}`, `{"taken":{"at":"19.07.2024"}}`, `{"taken":{"at":"2024-02-30"}}`, `{"taken":{"at":"1799-12-31"}}`,
		`{"taken":{"shift_minutes":0}}`, `{"taken":{"at":"2024-07-19T14:03","offset":841}}`, `{"taken":{"at":"2024-07-19T14:03+02:00"}}`,
		`{"taken":{"shift_minutes":60,"offset":60}}`, `{"taken":{"at":"2024-07-19","shift_minutes":60}}`, `{"taken":{"shift_minutes":200000000}}`,
		`{"taken":{"shift_minutes":9223372036854775807}}`, `{"taken":{"day":1}}`,
		`{"location":{}}`, `{"location":{"latitude":50}}`, `{"location":{"latitude":91,"longitude":0}}`, `{"location":{"latitude":50,"longitude":20,"none":true}}`,
		`{"location":{"place":0}}`, `{"location":{"place":1,"none":true}}`, `{"location":{"place":1,"latitude":50,"longitude":20}}`, `{"location":{"none":false}}`, `{"caption":3}`, `{"caption":"a\u0000b"}`,
		// The last letter becomes two when it is saved.
		`{"caption":"` + strings.Repeat("a", 2047) + `\u0958"}`,
		`{"caption":"` + strings.Repeat("a", 2049) + `"}`, `{"text":["a"]}`, `{"text":"a","landmarks":["b"]}`, `{"text":"` + strings.Repeat("a", 8193) + `"}`,
		`{"landmarks":"a"}`, `{"landmarks":[1]}`, `{"landmarks":["a\u0000b"]}`, `{"landmarks":["1","2","3","4","5","6","7","8","9"]}`, `{"landmarks":["` + strings.Repeat("a", 161) + `"]}`, `{"trash":false}`, `{"restore":null}`,
	} {
		if parsed, err := Parse([]byte(change)); err == nil {
			t.Errorf("%s is accepted as %+v", change, parsed.kind)
		} else if _, explained := errors.AsType[photolist.InputError](err); !explained {
			t.Errorf("%s: nobody can read %q", change, err)
		}
	}
}

// Between two parts of a large change, somebody can choose another cover.
func TestPhotosOfTwoPartsComeBackWithTheFirstCover(t *testing.T) {
	t.Parallel()
	var all *removed
	for _, part := range []removed{
		{album: "a", photos: []string{"1"}, positions: map[string]int32{"1": 1}},
		{album: "a", photos: []string{"2"}, positions: map[string]int32{"2": 2}, cover: "2"},
		{album: "a", photos: []string{"3"}, positions: map[string]int32{"3": 3}, cover: "3"},
	} {
		all = all.with(&part)
	}
	undo := all.undo()
	if len(undo) != 1 || len(undo[0].Photos) != 3 || !strings.Contains(string(undo[0].Change), `"cover":"2"`) {
		t.Errorf("%+v", undo)
	}
}
