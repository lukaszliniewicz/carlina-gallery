//go:build integration

package runtimeconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBrowserVertexAppendProjectionAgainstPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	service, repository := newRuntimeConfigIntegrationService(t, ctx, pool)
	admin := insertRuntimeConfigAdmin(t, ctx, pool, "vertex.append.integration")
	session := insertRuntimeConfigSession(t, ctx, pool, admin, time.Now().UTC().Add(time.Hour))
	base, err := service.StageBrowserRuntimeInitial(ctx, admin, session, InitialBrowserRuntimePresetSigLIP2CPU, []byte(runtimeConfigBearer), "base")
	if err != nil {
		t.Fatal(err)
	}
	baseRevision, err := repository.GetRevision(ctx, base.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := DecodeDocument(baseRevision.Document)
	if err != nil {
		t.Fatal(err)
	}
	credential := []byte(`{"test":"opaque"}`)
	staged, err := service.StageBrowserVertex(ctx, admin, session, BrowserAddVertexInput{ExpectedBaseRevisionID: base.RevisionID, Credential: credential}, "append")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(credential, []byte{0}) != len(credential) {
		t.Fatal("credential not wiped")
	}
	if staged.SupersedesID != base.RevisionID || len(staged.Providers) != 2 {
		t.Fatalf("unexpected projection: %+v", staged)
	}
	encoded, err := json.Marshal(staged)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("opaque")) || bytes.Contains(encoded, []byte(before.Providers[0].CredentialSlotID)) {
		t.Fatal("projection leaked credential or slot")
	}
	afterRevision, err := repository.GetRevision(ctx, staged.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := DecodeDocument(afterRevision.Document)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, provider := range after.Providers {
		if provider.Key == before.Providers[0].Key {
			found = true
			if !reflect.DeepEqual(provider, before.Providers[0]) {
				t.Fatal("CPU provider changed")
			}
		}
	}
	if !found {
		t.Fatal("CPU provider missing")
	}
	second := []byte(`{}`)
	_, err = service.StageBrowserVertex(ctx, admin, session, BrowserAddVertexInput{ExpectedBaseRevisionID: staged.RevisionID, Credential: second}, "duplicate")
	if !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
}
