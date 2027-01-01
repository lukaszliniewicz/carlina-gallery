package api

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const (
	megabyte = 1 << 20
	gigabyte = 1 << 30

	// What the previews of a photo take in a gallery without photos: the two small ones,
	// and the large one.
	smallPreviewBytes = 155_000
	largePreviewBytes = 720_000
)

// setup is how far the gallery is, as a program sees it. The names of settings are those
// that change_settings takes.
type setup struct {
	Photos int `json:"photos"`
	// Folders are missing if the key is not for them.
	Folders   []shownFolder  `json:"folders,omitempty"`
	Computer  shownComputer  `json:"computer"`
	Settings  shownSettings  `json:"settings"`
	Previews  backlog        `json:"previews"`
	Choices   shownChoices   `json:"preview_choices"`
	Faces     backlog        `json:"faces"`
	OwnModel  shownOwnModel  `json:"own_search_model"`
	Models    []shownModel   `json:"models"`
	Libraries []shownLibrary `json:"libraries"`
	People    []shownPerson  `json:"people"`

	// What follows is only for the advice.
	small, large float64 // bytes of the previews of a photo
	seesFolders  bool
	signedIn     bool // to a Nextcloud
	searchModels search.SearchModels
}

type shownComputer struct {
	Processors   int     `json:"processors"`
	MemoryGB     float64 `json:"memory_gb"`
	FreeMemoryGB float64 `json:"free_memory_gb"`
	// DiskGB is the disk with the previews.
	DiskGB     float64 `json:"disk_gb"`
	FreeDiskGB float64 `json:"free_disk_gb"`
}

type shownSettings struct {
	LargestFileMB  int64                `json:"largest_file_mb"`
	TemporaryMB    int64                `json:"temporary_space_mb"`
	RescanMinutes  int                  `json:"rescan_minutes"`
	Pace           importsettings.Pace  `json:"pace"`
	PreviewFormat  media.PreviewFormat  `json:"preview_format"`
	PreviewQuality media.PreviewQuality `json:"preview_quality"`
	LargeInAdvance bool                 `json:"large_previews_in_advance"`
	Faces          bool                 `json:"faces"`
	MapStyle       string               `json:"map_style"`
	Nextcloud      string               `json:"nextcloud"`
	OwnNetwork     bool                 `json:"own_network,omitempty"`
	SearchModel    string               `json:"search_model"`
}

// shownChoices is what each choice for previews would mean, for all photos that are here
// or on their way.
type shownChoices struct {
	Photos int `json:"photos"`
	// Measured says that the numbers come from enough photos of this gallery.
	Measured bool          `json:"measured"`
	Choices  []shownChoice `json:"choices"`
}

type shownChoice struct {
	Format         media.PreviewFormat  `json:"preview_format"`
	Quality        media.PreviewQuality `json:"preview_quality"`
	LargeInAdvance bool                 `json:"large_previews_in_advance"`
	GB             float64              `json:"gb"`
	Hours          float64              `json:"hours"`
	// These are the times until a large preview is on the screen.
	OpensMS      int `json:"opens_ms"`
	FirstOpensMS int `json:"first_opens_ms"`
}

type backlog struct {
	Waiting int `json:"waiting"`
	Failed  int `json:"failed"`
}

// shownOwnModel is the model for search by meaning that this computer can run itself.
type shownOwnModel struct {
	State     string             `json:"state"`
	MB        int64              `json:"mb"`
	FetchedMB int64              `json:"fetched_mb"`
	Problem   modelfiles.Problem `json:"problem,omitempty"`
	// Hours is for all photos, once the model is there.
	Hours float64 `json:"hours"`
}

// shownModel is a model of a connected AI service.
type shownModel struct {
	// SearchModel is the ID for change_settings, and empty for a model that only describes.
	SearchModel string `json:"search_model,omitempty"`
	Service     string `json:"service"`
	Name        string `json:"name"`
	Describes   bool   `json:"describes,omitempty"`
	LooksAgain  bool   `json:"looks_again,omitempty"`
	Problem     string `json:"problem,omitempty"`
}

type shownLibrary struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	TimeZone string        `json:"time_zone,omitempty"`
	Search   *shownSearch  `json:"search,omitempty"`
	Members  []shownMember `json:"members"`
	// Outside says of each AI service outside the house whether it may have photos.
	Outside map[string]string `json:"outside,omitempty"`
}

type shownSearch struct {
	On      bool `json:"on"`
	Ready   int  `json:"ready"`
	Waiting int  `json:"waiting,omitempty"`
	Failed  int  `json:"failed,omitempty"`
}

type shownMember struct {
	Person    string                     `json:"person"`
	Role      string                     `json:"role"`
	Locations identity.LocationPrecision `json:"locations"`
}

type shownPerson struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Administrator bool   `json:"administrator,omitempty"`
	SwitchedOff   bool   `json:"switched_off,omitempty"`
}

func checkSetup(visit *visit, _ struct{}) ([]mcp.Content, error) {
	found, err := visit.setup()
	if err != nil {
		return nil, err
	}
	content, err := data(found)
	return append(content, saying("What is left, or could be better:\n- %s", strings.Join(found.advice(visit.page), "\n- "))...), err
}

func (visit *visit) setup() (setup, error) {
	var (
		here      computer.Computer
		limits    importsettings.Limits
		pictures  previews.Status
		choices   previews.Choices
		faceState faces.Status
		chosenMap mapsettings.Map
		nextcloud nextcloudsettings.Server
		services  struct{ Providers []aisettings.Provider }
		ownModel  aisettings.OwnModel
		found     setup
		people    struct{ Users []identity.User }
		libraries struct{ Libraries []identity.LibraryDirectory }
	)
	for address, answer := range map[string]any{
		"computer": &here, "settings/importing": &limits, "settings/previews": &pictures, "settings/previews/choices": &choices, "settings/faces": &faceState,
		"settings/map": &chosenMap, "settings/nextcloud": &nextcloud, "settings/ai": &services, "settings/ai/search": &found.searchModels, "settings/ai/search/own": &ownModel,
		"users": &people, "libraries": &libraries,
	} {
		if err := visit.ask(http.MethodGet, "/api/v1/admin/"+address, nil, answer); err != nil {
			return setup{}, err
		}
	}
	found.Photos = pictures.Photos
	found.Computer = shownComputer{here.Processors, gigabytes(here.MemoryBytes), gigabytes(here.FreeMemoryBytes), gigabytes(here.DiskBytes), gigabytes(here.FreeDiskBytes)}
	found.Settings = shownSettings{
		LargestFileMB: limits.LargestFileBytes / megabyte, TemporaryMB: limits.TemporarySpaceBytes / megabyte, RescanMinutes: limits.RescanMinutes, Pace: limits.Pace,
		PreviewFormat: pictures.Format, PreviewQuality: pictures.Quality, LargeInAdvance: pictures.LargeInAdvance, Faces: faceState.Enabled, MapStyle: chosenMap.StyleURL, Nextcloud: nextcloud.URL, OwnNetwork: nextcloud.OwnNetwork,
		SearchModel: cmp.Or(found.searchModels.NextSpaceID, found.searchModels.SpaceID),
	}
	found.Previews, found.Faces = backlog{pictures.Waiting, pictures.Failed}, backlog{faceState.Waiting, faceState.Failed}
	found.weigh(choices)
	found.OwnModel = shownOwnModel{ownModel.State, ownModel.Bytes / megabyte, ownModel.FetchedBytes / megabyte, ownModel.Problem, hours(ownModel.Seconds)}
	found.Models = modelsOf(services.Providers)
	for _, person := range people.Users {
		found.People = append(found.People, shownPerson{person.ID, person.DisplayName, person.SystemRole == identity.SystemRoleAdmin, person.State != "active"})
	}
	session := visit.session()
	for _, directory := range libraries.Libraries {
		library, err := visit.libraryOf(directory, session.User.ID)
		if err != nil {
			return setup{}, err
		}
		found.Libraries = append(found.Libraries, library)
	}
	if found.seesFolders = isFor(session, identity.ScopeImportRead, identity.ScopeImport); found.seesFolders {
		var err error
		if found.Folders, err = visit.folders(); err != nil {
			return setup{}, err
		}
		var accounts struct{ Connectors []identity.ConnectorAccount }
		if err := visit.ask(http.MethodGet, "/api/v1/connectors", nil, &accounts); err != nil {
			return setup{}, err
		}
		found.signedIn = len(accounts.Connectors) > 0
	}
	return found, nil
}

func (found *setup) weigh(choices previews.Choices) {
	found.small, found.large = smallPreviewBytes, largePreviewBytes
	found.Choices = shownChoices{Photos: choices.Photos, Measured: choices.Measured}
	for _, choice := range choices.Choices {
		found.Choices.Choices = append(found.Choices.Choices, shownChoice{choice.Format, choice.Quality, choice.LargeInAdvance, gigabytes(choice.Bytes), hours(choice.Seconds), choice.OpensMS, choice.FirstOpensMS})
		if choices.Photos == 0 || choice.Format != found.Settings.PreviewFormat || choice.Quality != found.Settings.PreviewQuality {
			continue
		}
		if each := float64(choice.Bytes) / float64(choices.Photos); choice.LargeInAdvance {
			found.large = each
		} else {
			found.small = each
		}
	}
	if choices.Photos > 0 {
		found.large -= found.small
	}
}

// modelsOf leaves out the addresses of services and what else is sent to them.
func modelsOf(services []aisettings.Provider) []shownModel {
	models := []shownModel{}
	for _, service := range services {
		for _, model := range service.Models {
			models = append(models, shownModel{SearchModel: model.SpaceID, Service: service.Key, Name: model.Name, Describes: service.CanDescribe, Problem: string(model.Problem)})
		}
		if service.Judges != nil {
			models = append(models, shownModel{Service: service.Key, Name: service.Judges.Model, LooksAgain: true, Problem: string(service.Judges.Problem)})
		}
		if service.Describes != nil {
			models = append(models, shownModel{Service: service.Key, Name: service.Describes.Model, Describes: true, Problem: string(service.Describes.Problem)})
		}
	}
	return models
}

// libraryOf also has the settings of a library that belongs to the person. Those of
// somebody else are not theirs to see.
func (visit *visit) libraryOf(directory identity.LibraryDirectory, userID string) (shownLibrary, error) {
	library := shownLibrary{ID: directory.LibraryID, Name: directory.Name, Members: []shownMember{}}
	role := ""
	for _, member := range directory.Members {
		library.Members = append(library.Members, shownMember{member.UserID, member.Role, member.LocationPrecision})
		if member.UserID == userID {
			role = member.Role
		}
	}
	address := "/api/v1/libraries/" + url.PathEscape(library.ID)
	if role == identity.MembershipRoleOwner {
		var zone identity.TimeZone
		if err := visit.ask(http.MethodGet, address+"/time-zone", nil, &zone); err != nil {
			return shownLibrary{}, err
		}
		library.TimeZone = zone.Name
	}
	if role != identity.MembershipRoleOwner && role != identity.MembershipRoleManager {
		return library, nil
	}
	var searching search.LibrarySearch
	if err := visit.ask(http.MethodGet, address+"/search", nil, &searching); err != nil {
		return shownLibrary{}, err
	}
	library.Search, library.Outside = &shownSearch{On: searching.Enabled && !searching.Paused}, map[string]string{}
	for _, model := range searching.Models {
		library.Search.Ready, library.Search.Waiting, library.Search.Failed = model.Ready, model.Waiting, model.Failed
		if model.External {
			library.Outside[model.Provider+", for search"] = allowedOf(model.Approvals)
		}
	}
	var describing struct{ Providers []consents.Provider }
	if err := visit.ask(http.MethodGet, address+"/consents", nil, &describing); err != nil {
		return shownLibrary{}, err
	}
	for _, service := range describing.Providers {
		library.Outside[service.Key+", for descriptions"] = allowedOf(service.Approvals)
	}
	return library, nil
}

func allowedOf(approvals []consents.Approval) string {
	allowed := 0
	for _, approval := range approvals {
		if approval.Allowed && !approval.Outdated {
			allowed++
		}
	}
	switch allowed {
	case 0:
		return "not allowed"
	case len(approvals):
		return "allowed"
	}
	return "allowed for a part"
}

func gigabytes(bytes int64) float64 { return float64(bytes*10/gigabyte) / 10 }

func hours(seconds int64) float64 { return math.Round(float64(seconds)/360) / 10 }

// advice says what is missing and what would suit this computer. It has no names, which
// come from people, so all of it is the gallery's own word.
func (found setup) advice(page func(string) string) []string {
	said := []string{}
	say := func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }
	settings := found.Settings

	if len(found.Libraries) == 0 {
		say("There is no library. change_library makes one.")
	}
	if found.seesFolders {
		found.adviseOnFolders(say, page)
	}
	found.adviseOnSpace(say)
	if found.Previews.Failed > 0 {
		say("Previews that could not be made: %d. change_settings tries them again.", found.Previews.Failed)
	}
	if settings.MapStyle == "" {
		say("There is no map. change_settings takes a map_style.")
	}
	found.adviseOnModels(say, page)
	if !settings.Faces {
		say("Nobody is found by their face. With the setting faces, this computer searches all photos for them. They do not leave the house.")
	}
	members := map[string]bool{}
	for _, library := range found.Libraries {
		for _, member := range library.Members {
			members[member.Person] = true
		}
	}
	active, outside := 0, 0
	for _, person := range found.People {
		if !person.SwitchedOff {
			active++
			if !members[person.ID] {
				outside++
			}
		}
	}
	if active == 1 {
		say("Nobody else has an account. The person makes accounts at %s, because passwords are not for programs. Then change_library gives access.", page("accounts"))
	}
	if outside > 0 {
		say("People with an account and no library: %d. change_library gives them access.", outside)
	}
	if len(said) == 0 {
		say("Nothing.")
	}
	return said
}

func (found setup) adviseOnSpace(say func(string, ...any)) {
	free, large := found.Computer.FreeDiskGB, float64(found.Photos)*found.large/gigabyte
	each := found.small
	if found.Settings.LargeInAdvance {
		each += found.large
	}
	switch {
	case found.Photos == 0:
		say("The disk has room for the previews of about %.0f photos, or of %.0f with large_previews_in_advance, with which photos open faster.",
			free*gigabyte/found.small, free*gigabyte/(found.small+found.large))
	case float64(found.Previews.Waiting)*each/gigabyte > free:
		say("The previews that are still to be made do not fit on the disk. Without large_previews_in_advance they take a fifth.")
	case found.Settings.LargeInAdvance:
	case large < free/2:
		say("Large previews of all photos would take about %.0f GB, which fits. With large_previews_in_advance, photos open faster.", large)
	default:
		say("Large previews of all photos would take about %.0f GB. That is much for this disk, so large_previews_in_advance is better off.", large)
	}
	if float64(found.Settings.TemporaryMB)/1024 > free {
		say("temporary_space_mb is more than the disk has left.")
	}
}

func (found setup) adviseOnFolders(say func(string, ...any), page func(string) string) {
	if len(found.Folders) == 0 {
		say("No folder with photos has been added. check_folders shows what there is, and change_folder adds one.")
	}
	away, waiting, failed := 0, 0, 0
	for _, folder := range found.Folders {
		if folder.Unavailable != nil {
			away++
		}
		waiting, failed = waiting+folder.Waiting, failed+folder.Failed
	}
	if away > 0 {
		say("Folders that cannot be read: %d, see unavailable.", away)
	}
	if waiting > 0 {
		say("Photos that are still coming in: %d.", waiting)
	}
	if failed > 0 {
		say("Files that could not be read: %d. check_folders says which, and why.", failed)
	}
	if found.Settings.Nextcloud == "" {
		say("No Nextcloud is set. If they have one, change_settings takes its address.")
	} else if !found.signedIn {
		say("The person has not signed in to Nextcloud, which only they can do, at %s.", page("account"))
	}
}

func (found setup) adviseOnModels(say func(string, ...any), page func(string) string) {
	searching, describing, broken := 0, 0, 0
	for _, model := range found.Models {
		if model.SearchModel != "" {
			searching++
		}
		if model.Describes {
			describing++
		}
		if model.Problem != "" && model.Problem != string(aisettings.ProblemFetching) {
			broken++
		}
	}
	if broken > 0 {
		say("Models with a problem: %d. After it is put right, change_settings with check_service tries again.", broken)
	}
	own := found.OwnModel
	if own.State == "fetching" {
		say("The model for search by meaning is on its way: %d of %d MB.", own.FetchedMB, own.MB)
	}
	if own.Problem != "" && own.Problem != modelfiles.NoConnection {
		say("It does not go on, see problem in own_search_model. When that is put right, change_settings with own_search_model tries again.")
	}
	switch {
	case searching == 0:
		say("Nobody can search by meaning, for example for children on a beach. With own_search_model, this computer does it: the gallery fetches %d MB and then needs about %.1f hours for all photos, which do not leave the house. The person can also connect an AI service at %s, because its key is not for programs.", own.MB, own.Hours, page("ai"))
	case found.Settings.SearchModel == "":
		say("No model is chosen for search by meaning. change_settings takes a search_model.")
	default:
		off := 0
		for _, library := range found.Libraries {
			if library.Search != nil && !library.Search.On {
				off++
			}
		}
		if off > 0 {
			say("Libraries without search by meaning: %d. change_library switches it on.", off)
		}
	}
	if describing == 0 {
		say("No AI service describes photos. The person connects one at %s, or a program like you does it, with a key that is for that.", page("ai"))
	}
	if found.searchModels.Libraries > 0 {
		say("Libraries that do not let the search model have their photos: %d. Only a person decides that, at %s.", found.searchModels.Libraries, page("library"))
	}
}

type settingsInput struct {
	LargestFileMB    *int64               `json:"largest_file_mb,omitempty" jsonschema:"larger files stay out"`
	TemporarySpaceMB *int64               `json:"temporary_space_mb,omitempty" jsonschema:"for copies while photos come in, at least largest_file_mb"`
	RescanMinutes    *int                 `json:"rescan_minutes,omitempty" jsonschema:"how often the folders are looked through"`
	Pace             importsettings.Pace  `json:"pace,omitempty" jsonschema:"full reads a photo for each processor, as far as the memory goes. background leaves most of the computer to other programs"`
	PreviewFormat    media.PreviewFormat  `json:"preview_format,omitempty" jsonschema:"jpeg, or jxl, which takes less space. Who cannot read JPEG XL gets a JPEG that is made at that moment"`
	PreviewQuality   media.PreviewQuality `json:"preview_quality,omitempty" jsonschema:"compact, balanced or fine. Or a number of its own for the encoder, from q50 to q95"`
	LargeInAdvance   *bool                `json:"large_previews_in_advance,omitempty" jsonschema:"or else a large one is made when somebody opens the photo"`
	Faces            *bool                `json:"faces,omitempty" jsonschema:"search photos for faces. Somebody can choose a stronger model for it in the settings, after reading its terms"`
	MapStyle         *string              `json:"map_style,omitempty" jsonschema:"address of a MapLibre style, such as https://tiles.openfreemap.org/styles/liberty, or empty for no map. Its server learns which areas people look at"`
	Nextcloud        *string              `json:"nextcloud,omitempty" jsonschema:"its address as in a browser, or empty for none"`
	OwnNetwork       *bool                `json:"own_network,omitempty" jsonschema:"whether that Nextcloud is in the home network"`
	Expected         *int                 `json:"expected,omitempty" jsonschema:"for another Nextcloud address: how many accounts have to sign in again, as the call without it says"`
	SearchModel      string               `json:"search_model,omitempty" jsonschema:"of a model in check_setup"`
	OwnSearchModel   bool                 `json:"own_search_model,omitempty" jsonschema:"fetch the model for search by meaning that this computer runs itself, and switch search on in the libraries of this person"`
	CheckService     string               `json:"check_service,omitempty" jsonschema:"service of a model, to test it again"`
	Again            string               `json:"again,omitempty" jsonschema:"failed_previews, failed_faces, or all_previews, which takes long: those of another format or quality than the chosen one, or all if there are none"`
}

func changeSettings(visit *visit, input settingsInput) ([]mcp.Content, error) {
	const settings = "/api/v1/admin/settings/"
	done := []string{}
	stopped := func(name string, err error) error {
		if len(done) > 0 {
			return fmt.Errorf("%s: %w. This is done: %s", name, err, strings.Join(done, ", "))
		}
		return fmt.Errorf("%s: %w. Nothing has changed", name, err)
	}
	change := func(name, method, address string, body any) error {
		if _, err := visit.fetch(method, settings+address, body); err != nil {
			var refused refusal
			if errors.As(err, &refused) && refused.status < http.StatusInternalServerError {
				return stopped(name, err)
			}
			return fmt.Errorf("%s: %w. It may have changed all the same, which check_setup shows. What comes before it is done: %s",
				name, err, cmp.Or(strings.Join(done, ", "), "nothing"))
		}
		done = append(done, name)
		return nil
	}
	// This comes first, because it may need another call.
	if input.Nextcloud != nil || input.OwnNetwork != nil {
		var server struct {
			nextcloudsettings.Server
			Accounts int `json:"accounts"`
		}
		if err := visit.ask(http.MethodGet, settings+"nextcloud", nil, &server); err != nil {
			return nil, stopped("nextcloud", err)
		}
		before := server.URL
		if input.Nextcloud != nil {
			server.URL = strings.TrimSpace(*input.Nextcloud)
		}
		if input.OwnNetwork != nil {
			server.OwnNetwork = *input.OwnNetwork
		}
		if server.URL != "" {
			if _, err := visit.fetch(http.MethodPost, settings+"nextcloud/test", server.Server); err != nil {
				return nil, fmt.Errorf("nextcloud: %w. Nothing has changed", err)
			}
			if server.URL != before && server.Accounts > 0 && (input.Expected == nil || *input.Expected != server.Accounts) {
				return saying("Nothing has changed yet. With another address, %d accounts have to sign in to Nextcloud again. If this is right, send the same with expected: %d.", server.Accounts, server.Accounts), nil
			}
		}
		if err := change("nextcloud", http.MethodPut, "nextcloud", server.Server); err != nil {
			return nil, err
		}
	}
	if input.LargestFileMB != nil || input.TemporarySpaceMB != nil || input.RescanMinutes != nil || input.Pace != "" {
		var limits importsettings.Limits
		if err := visit.ask(http.MethodGet, settings+"importing", nil, &limits); err != nil {
			return nil, stopped("importing", err)
		}
		if input.LargestFileMB != nil {
			limits.LargestFileBytes = megabytes(*input.LargestFileMB)
		}
		if input.TemporarySpaceMB != nil {
			limits.TemporarySpaceBytes = megabytes(*input.TemporarySpaceMB)
		}
		if input.RescanMinutes != nil {
			limits.RescanMinutes = *input.RescanMinutes
		}
		limits.Pace = cmp.Or(input.Pace, limits.Pace)
		if err := change("importing", http.MethodPut, "importing", limits); err != nil {
			return nil, err
		}
	}
	if input.PreviewFormat != "" || input.PreviewQuality != "" || input.LargeInAdvance != nil {
		var chosen previews.Status
		if err := visit.ask(http.MethodGet, settings+"previews", nil, &chosen); err != nil {
			return nil, stopped("previews", err)
		}
		if err := change("previews", http.MethodPut, "previews", map[string]any{
			"format": cmp.Or(input.PreviewFormat, chosen.Format), "quality": cmp.Or(input.PreviewQuality, chosen.Quality),
			"large_in_advance": *cmp.Or(input.LargeInAdvance, &chosen.LargeInAdvance),
		}); err != nil {
			return nil, err
		}
	}
	if input.OwnSearchModel {
		if err := visit.startOwnModel(); err != nil {
			return nil, fmt.Errorf("own_search_model: %w. What comes before it is done: %s", err, cmp.Or(strings.Join(done, ", "), "nothing"))
		}
		done = append(done, "own_search_model")
	}
	type step struct {
		wanted                bool
		name, method, address string
		body                  any
	}
	for _, step := range []step{
		{input.Faces != nil, "faces", http.MethodPut, "faces", map[string]any{"enabled": input.Faces}},
		{input.MapStyle != nil, "map_style", http.MethodPut, "map", map[string]any{"style_url": input.MapStyle}},
		{input.SearchModel != "", "search_model", http.MethodPut, "ai/search", map[string]any{"space_id": input.SearchModel}},
		{input.CheckService != "", "check_service", http.MethodPost, "ai/providers/" + url.PathEscape(input.CheckService) + "/check", nil},
		{input.Again == "failed_previews", input.Again, http.MethodPost, "previews/retry", nil},
		{input.Again == "all_previews", input.Again, http.MethodPost, "previews/remake", nil},
		{input.Again == "failed_faces", input.Again, http.MethodPost, "faces/retry", nil},
	} {
		if step.wanted {
			if err := change(step.name, step.method, step.address, step.body); err != nil {
				return nil, err
			}
		}
	}
	if len(done) == 0 {
		return nil, errors.New("say what is to change. check_setup shows the settings")
	}
	return saying("This is done: %s. check_setup shows how it goes on, and undo_change takes back what is different now.", strings.Join(done, ", ")), nil
}

// startOwnModel switches search on where this person can decide it as a member.
func (visit *visit) startOwnModel() error {
	var directory struct{ Libraries []identity.LibraryDirectory }
	if err := visit.ask(http.MethodGet, "/api/v1/admin/libraries", nil, &directory); err != nil {
		return err
	}
	person, libraries := visit.session().User.ID, []string{}
	for _, library := range directory.Libraries {
		if role := accessOf(directory.Libraries, library.LibraryID, person).Role; role == identity.MembershipRoleOwner || role == identity.MembershipRoleManager {
			libraries = append(libraries, library.LibraryID)
		}
	}
	var model aisettings.OwnModel
	if err := visit.ask(http.MethodPost, "/api/v1/admin/settings/ai/search/own", map[string]any{"library_ids": libraries}, &model); err != nil {
		return err
	}
	if model.Problem == modelfiles.NotPossible {
		return errors.New("the program for the model does not run on this computer")
	}
	return nil
}

// megabytes stays below what the gallery refuses in any case.
func megabytes(number int64) int64 {
	return min(max(number, 0), 2*importsettings.LargestAllowedBytes/megabyte) * megabyte
}

type libraryInput struct {
	Library   string `json:"library,omitempty" jsonschema:"ID, if there are several"`
	New       string `json:"new,omitempty" jsonschema:"name of a new library"`
	Language  string `json:"language,omitempty" jsonschema:"of the tags with which the new library begins: en or pl"`
	Owner     string `json:"owner,omitempty" jsonschema:"ID of the person who gets the new library. Without it, this person"`
	Name      string `json:"name,omitempty" jsonschema:"another name for the library"`
	TimeZone  string `json:"time_zone,omitempty" jsonschema:"such as Europe/Warsaw, for photos that do not say it"`
	Search    *bool  `json:"search,omitempty" jsonschema:"search by meaning"`
	TryAgain  bool   `json:"try_again,omitempty" jsonschema:"photos that the search model has failed on"`
	Person    string `json:"person,omitempty" jsonschema:"ID, from check_setup, of somebody whose access changes"`
	Role      string `json:"role,omitempty" jsonschema:"of the person: viewer, contributor (adds photos), manager (changes everything in it), owner or none"`
	Locations string `json:"locations,omitempty" jsonschema:"what the person sees of where photos were taken: exact, coarse or hidden"`
}

func changeLibrary(visit *visit, input libraryInput) ([]mcp.Content, error) {
	if input.New != "" {
		return visit.addLibrary(input)
	}
	library, err := visit.library(input.Library)
	if err != nil {
		return nil, err
	}
	address := "/api/v1/libraries/" + url.PathEscape(library)
	done := []string{}
	for _, step := range []struct {
		wanted bool
		name   string
		change func() error
	}{
		{input.Person != "", "access", func() error { return visit.changeAccess(library, input) }},
		{input.Name != "", "name", func() error { return visit.tell(http.MethodPut, address+"/name", map[string]any{"name": input.Name}) }},
		{input.TimeZone != "", "time_zone", func() error {
			return visit.tell(http.MethodPut, address+"/time-zone", map[string]any{"time_zone": input.TimeZone})
		}},
		{input.Search != nil, "search", func() error {
			return visit.tell(http.MethodPut, address+"/search", map[string]any{"enabled": input.Search})
		}},
		{input.TryAgain, "try_again", func() error { return visit.tell(http.MethodPost, address+"/search/retry", nil) }},
	} {
		if !step.wanted {
			continue
		}
		if err := step.change(); err != nil {
			return nil, fmt.Errorf("%s: %w. What comes before it is done: %s", step.name, err, cmp.Or(strings.Join(done, ", "), "nothing"))
		}
		done = append(done, step.name)
	}
	if len(done) == 0 {
		return nil, errors.New("say what is to change. check_setup shows the libraries and the people")
	}
	return saying("This is done: %s. undo_change takes back what is different now.", strings.Join(done, ", ")), nil
}

func (visit *visit) tell(method, address string, body any) error {
	_, err := visit.fetch(method, address, body)
	return err
}

func (visit *visit) addLibrary(input libraryInput) ([]mcp.Content, error) {
	var made struct {
		ID string `json:"library_id"`
	}
	if err := visit.ask(http.MethodPost, "/api/v1/admin/libraries", map[string]string{
		"name": input.New, "language": input.Language, "owner_id": cmp.Or(input.Owner, visit.session().User.ID),
	}, &made); err != nil {
		return nil, err
	}
	return saying("The library has the ID %s. Libraries cannot be deleted.", made.ID), nil
}

// changeAccess leaves what the program does not say as it is.
func (visit *visit) changeAccess(library string, input libraryInput) error {
	var answer struct{ Libraries []identity.LibraryDirectory }
	if err := visit.ask(http.MethodGet, "/api/v1/admin/libraries", nil, &answer); err != nil {
		return err
	}
	member := memberOf(answer.Libraries, library, input.Person)
	address := "/api/v1/admin/libraries/" + url.PathEscape(library) + "/members/" + url.PathEscape(input.Person)
	if input.Role == "none" {
		return visit.tell(http.MethodDelete, address, nil)
	}
	access := identity.Access{
		Role:              cmp.Or(input.Role, member.Role),
		LocationPrecision: cmp.Or(identity.LocationPrecision(input.Locations), member.LocationPrecision),
	}
	if access.Role == "" {
		return errors.New("this person has no access yet, so say which role they get")
	}
	return visit.tell(http.MethodPut, address, membershipRequest{access.Role, access.LocationPrecision, &member.Revision})
}
