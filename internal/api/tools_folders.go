package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

const maximumShownFailures = 50

type foldersInput struct {
	Folder string `json:"folder,omitempty" jsonschema:"ID of a folder, for its rules and the files that failed"`
	In     string `json:"in,omitempty" jsonschema:"ID of a place, to look into it"`
	Path   string `json:"path,omitempty" jsonschema:"where in the place, such as /2024. Without it, the top"`
	After  string `json:"after,omitempty" jsonschema:"next, from the page before"`
}

// shownFolder is a folder of the gallery and how it is doing.
type shownFolder struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	In      string `json:"in"`
	Library string `json:"library"`
	source.Status
}

// place is where new folders can come from.
type place struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// SignIn says that the account does not work until the person signs in again.
	SignIn bool `json:"sign_in_again,omitempty"`
}

func checkFolders(visit *visit, input foldersInput) ([]mcp.Content, error) {
	switch {
	case input.Folder != "":
		return visit.oneFolder(input.Folder)
	case input.In != "":
		return visit.lookInto(input)
	}
	folders, err := visit.folders()
	if err != nil {
		return nil, err
	}
	places, err := visit.places()
	if err != nil {
		return nil, err
	}
	content, err := data(map[string]any{"folders": folders, "places": places})
	if nextcloudEnabled(visit.request, visit.dependencies) && !slices.ContainsFunc(places, func(place place) bool { return galleryUUIDPattern.MatchString(place.ID) }) {
		content = append(content, saying("To have folders of a Nextcloud among the places, the person signs in to it at %s.", visit.page("account"))...)
	}
	return content, err
}

func (visit *visit) folders() ([]shownFolder, error) {
	var answer struct{ Sources []source.Binding }
	if err := visit.ask(http.MethodGet, "/api/v1/sources", nil, &answer); err != nil {
		return nil, err
	}
	folders := []shownFolder{}
	for _, one := range answer.Sources {
		in := one.ConnectorAccountID
		if in == "" {
			in = one.RootReference
		}
		folders = append(folders, shownFolder{one.ID, one.RootPath, in, one.LibraryName, one.Status})
	}
	return folders, nil
}

// places are the folders that the server offers to administrators, and the Nextcloud
// accounts of the person.
func (visit *visit) places() ([]place, error) {
	places := []place{}
	var server struct{ Roots []source.LocalRoot }
	if err := visit.ask(http.MethodGet, "/api/v1/sources/local-roots", nil, &server); isRefusal(err, "source_forbidden") {
		// Only administrators see them.
	} else if err != nil {
		return nil, err
	}
	for _, root := range server.Roots {
		places = append(places, place{ID: root.ID, Name: root.Label})
	}
	var nextcloud struct{ Connectors []identity.ConnectorAccount }
	if err := visit.ask(http.MethodGet, "/api/v1/connectors", nil, &nextcloud); err != nil {
		return nil, err
	}
	for _, account := range nextcloud.Connectors {
		places = append(places, place{account.ID, "Nextcloud: " + account.LoginName, account.State != "active"})
	}
	return places, nil
}

func isRefusal(err error, code string) bool {
	refused, is := errors.AsType[refusal](err)
	return is && refused.Code == code
}

// page is the address of a page of the settings, for what only a person can do.
func (visit *visit) page(name string) string { return visit.origin() + "/settings/" + name }

func (visit *visit) lookInto(input foldersInput) ([]mcp.Content, error) {
	address := "/api/v1/sources/local-roots/" + url.PathEscape(input.In) + "/directories"
	if galleryUUIDPattern.MatchString(input.In) {
		address = "/api/v1/connectors/nextcloud/" + input.In + "/directories"
	}
	where := map[string]string{"path": input.Path}
	switch {
	case input.After != "":
		where = map[string]string{"cursor": input.After}
	case input.Path == "":
		where["path"] = "/"
	}
	var answer struct {
		Path        string
		Directories []source.LocalDirectory
		NextCursor  string `json:"next_cursor"`
	}
	if err := visit.ask(http.MethodPost, address, where, &answer); err != nil {
		return nil, err
	}
	inside := struct {
		Path    string   `json:"path"`
		Folders []string `json:"folders"`
		Next    string   `json:"next,omitempty"`
	}{answer.Path, []string{}, answer.NextCursor}
	for _, folder := range answer.Directories {
		inside.Folders = append(inside.Folders, folder.Path)
	}
	return data(inside)
}

// shownRules are the rules of a folder, as change_folder takes them.
type shownRules struct {
	Rules      []source.SelectionRule `json:"rules"`
	Otherwise  source.SelectionAction `json:"otherwise"`
	IgnoreCase bool                   `json:"ignore_case,omitempty"`
}

func (visit *visit) oneFolder(id string) ([]mcp.Content, error) {
	address := "/api/v1/sources/" + url.PathEscape(id)
	var selection source.SelectionState
	if err := visit.ask(http.MethodGet, address+"/selection", nil, &selection); err != nil {
		return nil, err
	}
	rules := shownRules{[]source.SelectionRule{}, selection.ActivePolicy.DefaultAction, selection.ActivePolicy.CaseMode == source.SelectionCaseFolded}
	for _, rule := range selection.ActivePolicy.Rules {
		rules.Rules = append(rules.Rules, source.SelectionRule{Action: rule.Action, Matcher: rule.Matcher, Pattern: rule.Pattern})
	}
	shown := map[string]any{"selection": rules}
	if work := selection.Activation; work != nil {
		shown["new_rules"] = map[string]any{"state": work.State, "photos_compared": work.ChecksCompleted}
	}
	var answer struct{ Failed []source.FailedPhoto }
	// Names of files are only for whoever has added the folder.
	if err := visit.ask(http.MethodGet, address+"/failed", nil, &answer); err != nil && !isRefusal(err, "source_forbidden") && !isRefusal(err, "source_not_found") {
		return nil, err
	}
	if len(answer.Failed) > 0 {
		failed := map[string]string{}
		for _, photo := range answer.Failed[:min(len(answer.Failed), maximumShownFailures)] {
			failed[photo.Path] = photo.Reason
		}
		shown["failed"] = failed
	}
	return data(shown)
}

type folderInput struct {
	Folder     string       `json:"folder,omitempty" jsonschema:"ID. Without it, a new one"`
	In         string       `json:"in,omitempty" jsonschema:"for a new one: ID of the place, from check_folders"`
	Path       string       `json:"path,omitempty" jsonschema:"and the folder there, such as /2024, or / for everything"`
	Library    string       `json:"library,omitempty" jsonschema:"ID, for a new one if there are several libraries"`
	Rules      []folderRule `json:"rules,omitempty" jsonschema:"what comes in, in place of all rules and names that the folder has. The last one that fits a file decides"`
	Names      []string     `json:"names,omitempty" jsonschema:"files and folders that stay out wherever they are, such as Screenshots or *_cover.jpg, after the rules"`
	Otherwise  string       `json:"otherwise,omitempty" jsonschema:"for files that no rule fits: include (the default) or exclude"`
	IgnoreCase bool         `json:"ignore_case,omitempty"`
	Try        []string     `json:"try,omitempty" jsonschema:"paths of files, to see what the rules do with them. Nothing changes"`
	Expected   *int         `json:"expected,omitempty" jsonschema:"for new rules and remove: how many photos leave or come, as the call without it says"`
	Do         string       `json:"do,omitempty" jsonschema:"scan, retry (what has failed), remove, or stop (new rules that are not in effect yet)"`
}

type folderRule struct {
	Action  source.SelectionAction  `json:"action" jsonschema:"include or exclude"`
	Matcher source.SelectionMatcher `json:"matcher" jsonschema:"prefix (a folder with all in it), exact, glob (* and ? in a name, ** for folders) or regex (RE2, for the whole path)"`
	Pattern string                  `json:"pattern" jsonschema:"for a path that begins with / in the folder, such as /Phone/Screenshots or /**/*.png"`
}

// definition is what the gallery saves of the rules.
func (input folderInput) definition() (*source.SelectionDefinition, error) {
	definition := &source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}}
	if input.Otherwise != "" {
		definition.DefaultAction = source.SelectionAction(input.Otherwise)
	}
	if input.IgnoreCase {
		definition.CaseMode = source.SelectionCaseFolded
	}
	for _, rule := range input.Rules {
		definition.Rules = append(definition.Rules, source.SelectionRule(rule))
	}
	for _, name := range input.Names {
		if name = norm.NFC.String(strings.TrimSpace(name)); name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("%q is not a name. A path belongs into the rules", name)
		}
		if input.IgnoreCase {
			name = source.FoldSelection(name) // Such rules may have no capital letters.
		}
		// The page knows this form, and shows the name.
		pattern := strings.NewReplacer(`\?`, `[^/]`, `\*`, `[^/]*`).Replace(regexp.QuoteMeta(name))
		definition.Rules = append(definition.Rules, source.SelectionRule{
			Action: source.SelectionExclude, Matcher: source.SelectionMatchRegex, Pattern: `(?i).*/` + pattern + `(/.*)?`,
		})
	}
	return definition, nil
}

func changeFolder(visit *visit, input folderInput) ([]mcp.Content, error) {
	address := "/api/v1/sources/" + url.PathEscape(input.Folder)
	definition, err := input.definition()
	if err != nil {
		return nil, err
	}
	switch {
	case input.Folder == "" && len(input.Try) > 0:
		rules, err := source.CompileSelection(*definition)
		if err != nil {
			return nil, err
		}
		decisions := []source.SelectionDecision{}
		for _, path := range input.Try {
			decision, err := rules.Decide(path)
			if err != nil {
				return nil, err
			}
			decisions = append(decisions, decision)
		}
		return data(map[string]any{"tried": triedPaths(decisions)})
	case input.Folder == "":
		return visit.addFolder(input, definition)
	case input.Rules != nil || input.Names != nil || input.Otherwise != "":
		return visit.changeRules(address, input, definition)
	}
	switch input.Do {
	case "scan", "retry":
		if _, err := visit.fetch(http.MethodPost, address+"/"+input.Do, nil); err != nil {
			return nil, err
		}
		return saying("The gallery does this now. check_folders shows how far it is."), nil
	case "stop":
		return visit.stopRules(address)
	case "remove":
		return visit.removeFolder(address, input)
	}
	return nil, errors.New(`say what is to change: "rules", "names", or "do" with scan, retry, remove or stop`)
}

func (visit *visit) addFolder(input folderInput, definition *source.SelectionDefinition) ([]mcp.Content, error) {
	if input.In == "" || input.Path == "" {
		return nil, errors.New(`a new folder needs "in" and "path". check_folders shows what there is`)
	}
	library, err := visit.library(input.Library)
	if err != nil {
		return nil, err
	}
	folder := source.CreateGrantInput{LibraryID: library, RootPath: input.Path, Selection: definition}
	if galleryUUIDPattern.MatchString(input.In) {
		folder.ConnectorAccountID = input.In
	} else {
		folder.Kind, folder.RootID = "local_readonly", input.In
	}
	var answer struct {
		Created        bool
		Grant, Binding source.Binding
	}
	if err := visit.ask(http.MethodPost, "/api/v1/sources", folder, &answer); err != nil {
		return nil, err
	}
	id := answer.Grant.ID + answer.Binding.ID // one of them is there
	if !answer.Created {
		return nil, fmt.Errorf("this folder is in the gallery already. Its ID is %s", id)
	}
	return saying("The folder is added, with the ID %s, and its photos come in, the newest first. check_folders shows how far it is.", id), nil
}

// changeRules says first what new rules would do. The gallery counts it from the photos
// that it knows, without looking at the folder.
func (visit *visit) changeRules(address string, input folderInput, definition *source.SelectionDefinition) ([]mcp.Content, error) {
	var preview source.PreviewSelectionResult
	if err := visit.ask(http.MethodPost, address+"/selection/preview", source.PreviewSelectionInput{Definition: definition, Samples: input.Try}, &preview); err != nil {
		return nil, err
	}
	number := preview.Evaluation.Changed
	if len(input.Try) > 0 || input.Expected == nil || *input.Expected != number {
		shown := map[string]any{"photos_that_leave": preview.Evaluation.Hidden, "photos_that_come": preview.Evaluation.Reactivated}
		for name, examples := range map[string][]source.SelectionExample{"some_that_leave": preview.Leaving, "some_that_come": preview.Coming} {
			if len(examples) > 0 {
				shown[name] = examples
			}
		}
		if len(input.Try) > 0 {
			shown["tried"] = triedPaths(preview.CallerDecisions)
		}
		content, err := data(shown)
		return append(content, saying("Nothing has changed yet. If this is right, send the same rules with expected: %d.", number)...), err
	}
	var saved source.CreateSelectionPolicyResult
	if err := visit.ask(http.MethodPost, address+"/selection", source.CreateSelectionPolicyInput{Definition: *definition}, &saved); err != nil {
		return nil, err
	}
	var result source.SelectionActivationResult
	if err := visit.ask(http.MethodPost, address+"/selection/"+saved.Policy.ID+"/activate", nil, &result); err != nil {
		return nil, err
	}
	if result.Activation != nil && !result.Activated && result.Activation.State != "completed" {
		return saying("There are many photos, so the new rules take effect all at once in a few minutes. check_folders with this folder shows it. Until then, the rules before are in effect."), nil
	}
	return saying("The new rules are in effect. undo_change takes them back."), nil
}

// triedPaths says of each path what happens to it, and why.
func triedPaths(decisions []source.SelectionDecision) map[string]string {
	tried := map[string]string{}
	for _, decision := range decisions {
		why := "no rule fits"
		if rule := decision.WinningRule; rule != nil {
			why = fmt.Sprintf("rule %d, %s %s", rule.Ordinal+1, rule.Matcher, rule.Pattern)
		}
		tried[decision.Path] = fmt.Sprintf("%s (%s)", decision.Action, why)
	}
	return tried
}

func (visit *visit) stopRules(address string) ([]mcp.Content, error) {
	var selection source.SelectionState
	if err := visit.ask(http.MethodGet, address+"/selection", nil, &selection); err != nil {
		return nil, err
	}
	if selection.Activation == nil {
		return nil, errors.New("no new rules are on their way")
	}
	if _, err := visit.fetch(http.MethodPost, address+"/selection/activations/"+selection.Activation.ID+"/cancel", nil); err != nil {
		return nil, err
	}
	return saying("The rules stay as they were."), nil
}

func (visit *visit) removeFolder(address string, input folderInput) ([]mcp.Content, error) {
	folders, err := visit.folders()
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(folders, func(folder shownFolder) bool { return folder.ID == input.Folder })
	if index < 0 {
		return nil, errors.New("there is no such folder")
	}
	// While photos still come in, there are a few more with every call.
	photos, growing := folders[index].Photos, folders[index].Waiting > 0
	if input.Expected == nil || *input.Expected != photos && (!growing || *input.Expected < 0 || *input.Expected > photos) {
		return saying("Nothing has changed yet. %d photos of this folder would leave the gallery. The files stay where they are. If this is right, call this again with expected: %d.", photos, photos), nil
	}
	if _, err := visit.fetch(http.MethodDelete, address, nil); err != nil {
		return nil, err
	}
	return saying("The folder and its photos have left the gallery. The files are where they were. undo_change brings them back, with their albums and tags."), nil
}
