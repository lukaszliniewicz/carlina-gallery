package aisettings

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

func TestTheNameOfAModelSaysNothingAboutTheServer(t *testing.T) {
	for _, test := range []struct {
		id, provider string
		where        providers.Place
		want         UsedModel
	}{
		{"/srv/models/d1-2b.gguf", "192.168.1.20", providers.PlaceNetwork, UsedModel{Name: "d1-2b"}},
		{`C:\models\d1-2b.gguf`, "Workshop", providers.PlaceHere, UsedModel{Name: "d1-2b"}},
		{"qwen/qwen4-35b", "OpenRouter", providers.PlaceOutside, UsedModel{Name: "qwen4-35b", Service: "OpenRouter"}},
		// Without a name of its own, the service is called like its model.
		{"qwen/qwen4-35b", "qwen/qwen4-35b", providers.PlaceOutside, UsedModel{Name: "qwen4-35b"}},
	} {
		test.want.For, test.want.Where = LooksAgain, test.where
		if got := usedModel(LooksAgain, test.id, test.provider, test.where); got != test.want {
			t.Errorf("%s at %s: %+v, want %+v", test.id, test.provider, got, test.want)
		}
	}
}
