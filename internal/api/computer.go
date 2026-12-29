package api

import (
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

func registerComputerRoute(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/admin/computer", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		found, err := computer.Look(dependencies.Config.PreviewDirectory)
		if err != nil {
			dependencies.Logger.Error("look at the computer", "request_id", requestID(request), "error", observability.Cause(err))
			writeError(writer, request, http.StatusServiceUnavailable, "computer_unknown", "the gallery cannot say what this computer has")
			return
		}
		writeJSON(writer, http.StatusOK, found)
	})
}
