package photolist

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const someID = `"0f0e0d0c-0b0a-4908-8706-050403020100"`

func TestASelectionSaysWhatIsWrongWithIt(t *testing.T) {
	for _, test := range []struct{ text, want string }{
		{`{`, "has to be a JSON object"},
		{`[]`, "has to be a JSON object"},
		{`{"library":` + someID + `} {}`, "has to be a JSON object"},
		{`{}`, "has to have a condition"},
		{`{"colour":"red"}`, `unknown field "colour" in the selection`},
		{`{"folder":` + someID + `,"subfolder":true}`, `unknown field "subfolder" beside "folder"`},
		{`{"album":` + someID + `,"tag":` + someID + `}`, `unknown field "tag" beside "album"`},
		{`{"album":` + someID + `,"below":true}`, `unknown field "below" beside "album"`},
		{`{"all":[{"not":{"taken":{"form":"2024-01-01"}}}]}`, `unknown field "form" in "taken"`},
		{`{"rating":{"min":3,"stars":3}}`, `unknown field "stars" in "rating"`},
		{`{"folder":"holidays"}`, `value of "folder"`},
		{`{"folder":null}`, `value of "folder"`},
		{`{"folder":` + someID + `,"subfolders":"yes"}`, `value of "subfolders"`},
		{`{"source":"usb"}`, `value of "source"`},
		{`{"tag":` + someID + `,"from":"dog"}`, `value of "from"`},
		{`{"has":"dog"}`, `value of "has"`},
		{`{"taken":"2024-13"}`, `value of "taken"`},
		{`{"taken":"yesterday"}`, `value of "taken"`},
		{`{"taken":"2024-monsoon"}`, `value of "taken"`},
		{`{"country":"Poland"}`, `value of "country"`},
		{`{"taken":{}}`, `value of "taken"`},
		{`{"taken":{"from":"2024-02-01","before":"2024-01-01"}}`, `value of "taken"`},
		{`{"added":{"from":"2024-02-01T10:00:00+02:00"}}`, `value of "added"`},
		{`{"place":{"west":1,"south":2,"east":3}}`, `value of "place"`},
		{`{"place":"Hel"}`, `value of "place"`},
		{`{"place":1.5}`, `value of "place"`},
		{`{"place":{"west":1,"south":2,"east":3,"north":91}}`, `value of "place"`},
		{`{"place":{"latitude":1,"longitude":2,"radius_km":0}}`, `value of "place"`},
		{`{"type":"exe"}`, `value of "type"`},
		{`{"favourite":true}`, `value of "favourite"`},
		{`{"trashed":"yes"}`, `value of "trashed"`},
		{`{"rating":{"min":6}}`, `value of "rating"`},
		{`{"favourite":"library"}`, `value of "favourite"`},
		{`{"name":" "}`, `value of "name"`},
		{`{"words":"a\u0000b"}`, `value of "words"`},
		{`{"described":true}`, `value of "described"`},
		{`{"described":{}}`, `value of "described"`},
		{`{"described":{"by":"example"}}`, `unknown field "by" in "described"`},
		{`{"photos":["one"]}`, `value of "photos"`},
		{`{"all":{"album":` + someID + `}}`, `value of "all"`},
		{`{"any":null}`, `value of "any"`},
		{`{"not":[]}`, "has to be a JSON object"},
		{`{"all":[` + strings.Repeat(`{"corrected":true},`, 49) + `{"corrected":true}]}`, "more than 50 conditions"},
		{`{"words":"` + strings.Repeat("a ", 51) + `"}`, "more than 50 conditions"},
		{strings.Repeat(`{"not":`, 6) + `{"corrected":true}` + strings.Repeat("}", 6), "more than 6 levels"},
		{strings.Repeat(`{"not":`, 8000) + "{}" + strings.Repeat("}", 8000), "more than 6 levels"},
		{`{"name":"` + strings.Repeat("a", maximumSelectionBytes) + `"}`, "too long"},
	} {
		_, err := ParseSelection(test.text)
		if _, isInput := err.(InputError); !isInput || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%.80s: %v, want %q", test.text, err, test.want)
		}
	}
	for _, text := range []string{
		"", `{"all":[]}`, `{"any":[{"library":` + someID + `},{"source":"nextcloud"}]}`,
		strings.Repeat(`{"not":`, 5) + `{"corrected":true}` + strings.Repeat("}", 5),
		`{"all":[` + strings.Repeat(`{"corrected":true},`, 48) + `{"corrected":true}]}`,
	} {
		if _, err := ParseSelection(text); err != nil {
			t.Errorf("%.80s: %v", text, err)
		}
	}
}

func TestQuotationMarksKeepWordsTogether(t *testing.T) {
	for text, want := range map[string][]string{
		` red  "old house" boat `: {"red", "old house", "boat"},
		`"old house`:              {"old house"},
		`"" red`:                  {"red"},
	} {
		if got := words(text); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
}

func TestAPlaceBelongsToAnOrder(t *testing.T) {
	name := position{"img_1.jpg", strings.Trim(someID, `"`)}
	read, err := orders["name"].parse(*name.text())
	if err != nil || fmt.Sprint(*read) != fmt.Sprint(name) {
		t.Fatalf("read %v, %v", read, err)
	}
	for _, text := range []string{*name.text(), "a", "%", "bm90IGEgcGhvdG8", strings.Repeat("a", 60)} {
		if _, err := orders["taken"].parse(text); err == nil {
			t.Errorf("%q counts as a place in a list by date", text)
		}
	}
}
