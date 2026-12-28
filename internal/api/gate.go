package api

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// routes has a gate in front of every address, and remembers them all.
type routes struct {
	mux          *http.ServeMux
	dependencies Dependencies
	patterns     []string
}

func (routes *routes) HandleFunc(pattern string, handler http.HandlerFunc) {
	routes.patterns = append(routes.patterns, pattern)
	routes.mux.HandleFunc(pattern, gate(routes.dependencies, pattern, handler))
}

type programSession struct{}

// gate lets a program do what its key is for, and nothing else. Whether the person
// may do it as well is a question for the handler, as it is for a browser.
func gate(dependencies Dependencies, pattern string, next http.HandlerFunc) http.HandlerFunc {
	right := rights[pattern]
	return func(writer http.ResponseWriter, request *http.Request) {
		if programKey(request) == "" {
			next(writer, request)
			return
		}
		noStore(writer)
		if !allowUnsafeRequest(request, dependencies.Config.PublicURL) {
			writeError(writer, request, http.StatusForbidden, "cross_site_request_blocked", "cross-site requests are not permitted")
			return
		}
		session, ok := askForSession(writer, request, dependencies)
		if !ok {
			return
		}
		if len(right.scopes) == 0 {
			writeError(writer, request, http.StatusForbidden, "not_for_programs", cmp.Or(right.closed, notYet))
			return
		}
		if !requireScope(writer, request, session, right.scopes...) {
			return
		}
		next(writer, request.WithContext(context.WithValue(request.Context(), programSession{}, session)))
	}
}

// requireScope is always content with a browser. For a program, one of the scopes
// is enough.
func requireScope(writer http.ResponseWriter, request *http.Request, session identity.Session, scopes ...identity.Scope) bool {
	if isFor(session, scopes...) {
		return true
	}
	writeError(writer, request, http.StatusForbidden, "scope_missing", missingScopes(scopes).Error())
	return false
}

func isFor(session identity.Session, scopes ...identity.Scope) bool {
	return session.Program == nil || slices.ContainsFunc(scopes, func(scope identity.Scope) bool {
		return slices.Contains(session.Program.Scopes, scope)
	})
}

// missingScopes is the answer to a program with a key that is for something else.
type missingScopes []identity.Scope

func (scopes missingScopes) Error() string {
	return fmt.Sprintf("the key of this program is not for this, it would need %q", []identity.Scope(scopes))
}

// programKey returns the key that a program sends. A request with one never uses
// cookies. Other kinds of Authorization belong to a proxy in front of the gallery,
// or to the runs of analysis.
func programKey(request *http.Request) string {
	scheme, key, _ := strings.Cut(request.Header.Get("Authorization"), " ")
	if key = strings.TrimSpace(key); !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(key, identity.KeyPrefix) {
		return ""
	}
	return key
}

// programClient is what a program says about itself, for example "claude-code 2.3"
// for "claude-code/2.3 (cli)". Without a version it is only the language in which the
// program is written, such as "node".
func programClient(request *http.Request) string {
	first, _, _ := strings.Cut(clientLabel(request), " ")
	name, version, found := strings.Cut(first, "/")
	if !found {
		return ""
	}
	return strings.ToValidUTF8(name+" "+version, "")
}
