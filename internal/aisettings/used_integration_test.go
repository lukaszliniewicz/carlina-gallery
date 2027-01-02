//go:build integration

package aisettings

import (
	"net/http"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestEverybodyLearnsWhichModelsGetTheirPhotos(t *testing.T) {
	g := openOwnGallery(t)
	member := g.photos.AddMember(t, "member", "viewer")
	var stranger string
	if err := g.pool.QueryRow(g.ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ('stranger', 'Stranger', 'active', 'user') RETURNING user_id::text`).Scan(&stranger); err != nil {
		t.Fatal(err)
	}
	check := func(when, userID string, want ...UsedModel) {
		t.Helper()
		if got, err := g.server.UsedModels(g.ctx, userID); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %+v, %v, want %+v", when, got, err, want)
		}
	}
	check("a gallery without models", member)

	close(g.released)
	defer g.run()()
	actor := g.photos.ConnectProgram(t, g.admin.UserID, "Claude")
	if err := g.server.StartOwnModel(g.ctx, settings.Actor{UserID: actor.UserID, SessionID: actor.SessionID}, []string{g.library}); err != nil {
		t.Fatal(err)
	}
	own := search.OwnModel{Repository: g.server.search}
	g.wait(t, "the model is there", func(found OwnModel) bool {
		working, err := own.WorkingModels(g.ctx)
		return err == nil && len(working) == 1 && found.State == "ready"
	})
	first := UsedModel{For: FindsPhotos, Name: "SigLIP 2", Where: providers.PlaceHere}
	check("with the model of the gallery", member, first)

	address := testsupport.NewJudgeServer(t, func(asked testsupport.JudgeRequest) (int, float64) {
		return http.StatusOK, max(asked.Judged(), 0) // The pictures for the speed have no likelihood.
	})
	provider, err := g.server.Connect(g.ctx, g.admin, NewProvider{Kind: search.ProviderSecondLook, Name: "Workshop", Endpoint: address, Model: &NewModel{ID: "model"}})
	if err != nil {
		t.Fatal(err)
	}
	check("before the library lets it have photos", member, first)
	if err := pgx.BeginFunc(g.ctx, g.pool, func(transaction pgx.Tx) error {
		var providerID string
		if err := transaction.QueryRow(g.ctx, `SELECT provider_id::text FROM carlina.embedding_provider_profiles WHERE provider_key = $1`, provider.Key).Scan(&providerID); err != nil {
			return err
		}
		return consents.Give(g.ctx, transaction, consents.Actor{UserID: g.photos.UserID}, g.library, providerID, true, nil)
	}); err != nil {
		t.Fatal(err)
	}
	check("with a second look", member, first, UsedModel{For: LooksAgain, Name: "model", Where: providers.PlaceHere})
	check("somebody without a library", stranger)
}
