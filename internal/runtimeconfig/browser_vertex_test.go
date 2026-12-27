package runtimeconfig

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

func TestAppendBrowserVertexDocumentPreservesCPUAndRejectsDuplicate(t *testing.T) {
	cpu, err := initialBrowserRuntimeCPUDocument("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	before, err := DecodeDocument(cpu.JSON())
	if err != nil {
		t.Fatal(err)
	}
	added, err := appendBrowserVertexDocument(settings.RuntimeRevision{Document: cpu.JSON()}, "22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	after, err := DecodeDocument(added.JSON())
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Providers) != 2 {
		t.Fatalf("providers: %d", len(after.Providers))
	}
	for _, p := range after.Providers {
		if p.Key == before.Providers[0].Key && !reflect.DeepEqual(p, before.Providers[0]) {
			t.Fatal("CPU provider changed")
		}
	}
	if _, err := appendBrowserVertexDocument(settings.RuntimeRevision{Document: added.JSON()}, "33333333-3333-4333-8333-333333333333"); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestBrowserVertexInputRedactionAndWipe(t *testing.T) {
	credential := []byte("secret-value")
	input := BrowserAddVertexInput{Credential: credential}
	for _, s := range []string{fmt.Sprintf("%v", input), fmt.Sprintf("%#v", input)} {
		if strings.Contains(s, "secret-value") {
			t.Fatal("credential leaked")
		}
	}
	_, err := (*Service)(nil).StageBrowserVertex(context.Background(), "", "", input, "")
	if !errors.Is(err, ErrBrowserStageFailed) {
		t.Fatal(err)
	}
	for _, b := range credential {
		if b != 0 {
			t.Fatal("credential not wiped")
		}
	}
}
