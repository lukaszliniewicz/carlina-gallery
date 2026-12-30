package api

import "github.com/lukaszliniewicz/carlina-gallery/internal/identity"

// right says what a program needs for an address, and which tool is for it.
type right struct {
	// scopes of which one is enough. Without any, the address is closed.
	scopes []identity.Scope
	tool   string
	// also are other tools that ask the address if the key is for it.
	also []string
	// closed says why programs do not get in.
	closed string
}

func by(tool string, scopes ...identity.Scope) right { return right{scopes: scopes, tool: tool} }

func (right right) andFor(tools ...string) right {
	right.also = tools
	return right
}

// Why an address is closed to programs.
const (
	// otherwise is for what a page needs in its own way.
	otherwise  = "programs have a tool for this"
	forPeople  = "this is for a person, in a browser"
	secret     = "passwords, keys and accounts are for a person, in a browser"
	forGood    = "a person decides what is gone for good"
	touching   = "a person decides in which folders the gallery may change files"
	arranging  = "a person arranges folders and the photos in them, in a browser"
	leaving    = "a person decides which photos may leave the house"
	signingIn  = "signing in to Nextcloud needs a person, in a browser"
	needsNoKey = "this needs no key"
)

// rights has every address of the gallery. One that is not here is closed to
// programs, and a test fails.
var rights = map[string]right{
	// The server itself offers the tools that the key is for.
	"/mcp": by("all tools", identity.Scopes...),

	"GET /api/v1/photos":             by("find_photos", identity.ScopeView),
	"GET /api/v1/photos/{photoID}":   by("get_photos", identity.ScopeView),
	"GET /api/v1/photos/months":      by("sum_up_photos", identity.ScopeView),
	"GET /api/v1/photos/map":         by("sum_up_photos", identity.ScopeView),
	"POST /api/v1/photos/summary":    by("sum_up_photos", identity.ScopeView),
	"POST /api/v1/photos/within":     {closed: otherwise},
	"GET /api/v1/photos/suggestions": by("look_up", identity.ScopeView),
	"GET /api/v1/photos/places":      by("look_up", identity.ScopeView),
	"GET /api/v1/folders":            by("look_up", identity.ScopeView),
	"GET /api/v1/folders/{folderID}": by("look_up", identity.ScopeView),
	"GET /api/v1/albums":             by("look_up", identity.ScopeView),

	"GET /api/v1/previews/{previewID}": by("view_photos", identity.ScopePictures),
	"POST /api/v1/previews/requests":   by("view_photos", identity.ScopePictures),

	"GET /api/v1/people":                  by("look_up", identity.ScopeView),
	"GET /api/v1/people/{personID}":       by("look_up", identity.ScopeView),
	"GET /api/v1/people/{personID}/faces": by("look_up", identity.ScopeView),
	"GET /api/v1/people/{personID}/alike": by("look_up", identity.ScopeView),
	"GET /api/v1/people/others":           by("look_up", identity.ScopeView),
	"GET /api/v1/faces/{faceID}/picture":  by("view_photos", identity.ScopePictures),
	"DELETE /api/v1/faces/{faceID}":       {closed: otherwise},

	"GET /api/v1/gallery/assets/{assetID}/original": by("download_photos", identity.ScopeOriginals),
	"POST /api/v1/photos/archive":                   by("download_photos", identity.ScopeOriginals),
	"GET /api/v1/photos/archive/{token}":            by("download_photos", identity.ScopeOriginals),

	// changeScopes says which of them a change needs.
	"POST /api/v1/photos/changes": by("change_photos", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles),

	// Only what the program itself has changed.
	"GET /api/v1/changes":                  by("undo_change", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles, identity.ScopeTagList, identity.ScopeImport, identity.ScopeAdmin),
	"POST /api/v1/changes/{changeID}/undo": by("undo_change", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles, identity.ScopeTagList, identity.ScopeImport, identity.ScopeAdmin),

	"POST /api/v1/albums":                 by("change_album", identity.ScopeOrganise),
	"PATCH /api/v1/albums/{albumID}":      by("change_album", identity.ScopeOrganise),
	"DELETE /api/v1/albums/{albumID}":     by("change_album", identity.ScopeOrganise),
	"POST /api/v1/albums/{albumID}/order": by("change_album", identity.ScopeOrganise),

	"POST /api/v1/photos/{photoID}/faces":   by("change_people", identity.ScopeOrganise),
	"PATCH /api/v1/people/{personID}":       by("change_people", identity.ScopeOrganise),
	"POST /api/v1/people/{personID}/{what}": by("change_people", identity.ScopeOrganise),
	"POST /api/v1/people/faces":             by("change_people", identity.ScopeOrganise),
	"POST /api/v1/people/photos":            by("change_people", identity.ScopeOrganise),
	"POST /api/v1/people/join":              by("change_people", identity.ScopeOrganise),
	"POST /api/v1/people/doubts":            by("change_people", identity.ScopeOrganise),
	"POST /api/v1/people/doubts/{doubtID}":  by("change_people", identity.ScopeOrganise),

	"GET /api/v1/libraries/{libraryID}/taxonomy":           by("change_tag_list", identity.ScopeTagList),
	"POST /api/v1/libraries/{libraryID}/taxonomy/commands": by("change_tag_list", identity.ScopeTagList),

	// The program sends the files itself.
	"GET /api/v1/uploads/destinations": by("prepare_upload", identity.ScopeFiles),
	"POST /api/v1/uploads/known":       by("prepare_upload", identity.ScopeFiles),
	"POST /api/v1/uploads":             by("prepare_upload", identity.ScopeFiles),
	"GET /api/v1/uploads/{uploadID}":   by("prepare_upload", identity.ScopeFiles),

	// Describing photos needs nothing else. A program that is only for that sees the
	// photos of its claims, and how far the entries are for which it works.
	"POST /api/v1/queue/claims":                   by("next_photos", identity.ScopeDescribe),
	"POST /api/v1/queue/claims/{claimID}/results": by("submit_results", identity.ScopeDescribe),
	"PATCH /api/v1/queue/claims/{claimID}":        by("keep_photos", identity.ScopeDescribe),
	"GET /api/v1/queue":                           by("queue_status", identity.ScopeDescribe, identity.ScopeQueue),

	"POST /api/v1/queue":                 by("queue_photos", identity.ScopeQueue),
	"PATCH /api/v1/queue/{entryID}":      by("change_queue", identity.ScopeQueue),
	"DELETE /api/v1/queue/{entryID}":     by("change_queue", identity.ScopeQueue),
	"GET /api/v1/queue/{entryID}/photos": by("change_queue", identity.ScopeQueue),
	"POST /api/v1/queue/{entryID}/retry": by("change_queue", identity.ScopeQueue),
	"GET /api/v1/queue/tags":             by("change_queue", identity.ScopeQueue),
	"POST /api/v1/queue/tags":            by("change_queue", identity.ScopeQueue),

	"GET /api/v1/sources":                                         by("check_folders", identity.ScopeImportRead, identity.ScopeImport).andFor("change_folder", "check_setup"),
	"GET /api/v1/sources/{sourceID}/selection":                    by("check_folders", identity.ScopeImportRead, identity.ScopeImport).andFor("change_folder"),
	"GET /api/v1/sources/{sourceID}/failed":                       by("check_folders", identity.ScopeImportRead, identity.ScopeImport),
	"GET /api/v1/sources/local-roots":                             by("check_folders", identity.ScopeImportRead, identity.ScopeImport),
	"POST /api/v1/sources/local-roots/{rootID}/directories":       by("check_folders", identity.ScopeImportRead, identity.ScopeImport),
	"GET /api/v1/connectors":                                      by("check_folders", identity.ScopeImportRead, identity.ScopeImport).andFor("check_setup"),
	"POST /api/v1/connectors/nextcloud/{connectorID}/directories": by("check_folders", identity.ScopeImportRead, identity.ScopeImport),

	"POST /api/v1/sources":                                                  by("change_folder", identity.ScopeImport),
	"DELETE /api/v1/sources/{sourceID}":                                     by("change_folder", identity.ScopeImport),
	"POST /api/v1/sources/{sourceID}/scan":                                  by("change_folder", identity.ScopeImport),
	"POST /api/v1/sources/{sourceID}/retry":                                 by("change_folder", identity.ScopeImport),
	"POST /api/v1/sources/{sourceID}/selection":                             by("change_folder", identity.ScopeImport),
	"POST /api/v1/sources/{sourceID}/selection/preview":                     by("change_folder", identity.ScopeImport),
	"POST /api/v1/sources/{sourceID}/selection/{policyID}/activate":         by("change_folder", identity.ScopeImport),
	"POST /api/v1/sources/{sourceID}/selection/activations/{workID}/cancel": by("change_folder", identity.ScopeImport),

	"PUT /api/v1/sources/{sourceID}/nextcloud-folder":    {closed: touching},
	"DELETE /api/v1/sources/{sourceID}/nextcloud-folder": {closed: touching},

	// Some of these answer only somebody who manages the library.
	"GET /api/v1/admin/computer":                  by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/users":                     by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/libraries":                 by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin).andFor("change_library", "change_settings"),
	"GET /api/v1/admin/settings/ai":               by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/settings/ai/search":        by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/settings/ai/search/own":    by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/settings/importing":        by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin).andFor("change_settings"),
	"GET /api/v1/admin/settings/nextcloud":        by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin).andFor("change_settings"),
	"GET /api/v1/admin/settings/change-hook":      {closed: secret},
	"PUT /api/v1/admin/settings/change-hook":      {closed: secret},
	"GET /api/v1/admin/settings/previews":         by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin).andFor("change_settings"),
	"GET /api/v1/admin/settings/previews/choices": by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/settings/faces":            by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/admin/settings/map":              by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/libraries/{libraryID}/time-zone": by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/libraries/{libraryID}/search":    by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),
	"GET /api/v1/libraries/{libraryID}/consents":  by("check_setup", identity.ScopeAdminRead, identity.ScopeAdmin),

	"PUT /api/v1/admin/settings/importing":                 by("change_settings", identity.ScopeAdmin),
	"PUT /api/v1/admin/settings/nextcloud":                 by("change_settings", identity.ScopeAdmin),
	"POST /api/v1/admin/settings/nextcloud/test":           by("change_settings", identity.ScopeAdmin),
	"PUT /api/v1/admin/settings/previews":                  by("change_settings", identity.ScopeAdmin),
	"POST /api/v1/admin/settings/previews/samples":         {closed: forPeople},
	"GET /api/v1/admin/settings/previews/samples/{name}":   {closed: forPeople},
	"POST /api/v1/admin/settings/previews/retry":           by("change_settings", identity.ScopeAdmin),
	"POST /api/v1/admin/settings/previews/remake":          by("change_settings", identity.ScopeAdmin),
	"PUT /api/v1/admin/settings/faces":                     by("change_settings", identity.ScopeAdmin),
	"POST /api/v1/admin/settings/faces/retry":              by("change_settings", identity.ScopeAdmin),
	"PUT /api/v1/admin/settings/map":                       by("change_settings", identity.ScopeAdmin),
	"PUT /api/v1/admin/settings/ai/search":                 by("change_settings", identity.ScopeAdmin),
	"POST /api/v1/admin/settings/ai/search/own":            by("change_settings", identity.ScopeAdmin),
	"DELETE /api/v1/admin/settings/ai/search/own":          {closed: forPeople},
	"POST /api/v1/admin/settings/ai/providers/{key}/check": by("change_settings", identity.ScopeAdmin),

	"POST /api/v1/admin/libraries":                                by("change_library", identity.ScopeAdmin),
	"PUT /api/v1/libraries/{libraryID}/name":                      by("change_library", identity.ScopeAdmin),
	"PUT /api/v1/libraries/{libraryID}/time-zone":                 by("change_library", identity.ScopeAdmin),
	"PUT /api/v1/libraries/{libraryID}/search":                    by("change_library", identity.ScopeAdmin),
	"POST /api/v1/libraries/{libraryID}/search/retry":             by("change_library", identity.ScopeAdmin),
	"PUT /api/v1/admin/libraries/{libraryID}/members/{userID}":    by("change_library", identity.ScopeAdmin),
	"DELETE /api/v1/admin/libraries/{libraryID}/members/{userID}": by("change_library", identity.ScopeAdmin),

	"GET /api/v1/photos/labels":                                                    {closed: otherwise},
	"GET /api/v1/places":                                                           {closed: otherwise},
	"POST /api/v1/people/undo/{stepID}":                                            {closed: otherwise},
	"GET /api/v1/albums/{albumID}":                                                 {closed: otherwise},
	"GET /api/v1/photos/trash/problems":                                            {closed: otherwise},
	"POST /api/v1/gallery/assets/{assetID}/deep-zoom/prepare":                      {closed: otherwise},
	"GET /api/v1/gallery/assets/{assetID}/deep-zoom/info.json":                     {closed: otherwise},
	"GET /api/v1/gallery/assets/{assetID}/deep-zoom/{region}/{size}/0/default.jpg": {closed: otherwise},
	"DELETE /api/v1/gallery/assets/{assetID}/deep-zoom/cache":                      {closed: otherwise},
	"POST /api/v1/uploads/{uploadID}/cancel":                                       {closed: otherwise},

	"DELETE /api/v1/admin/settings/faces":         {closed: forGood},
	"PATCH /api/v1/sources/{sourceID}":            {closed: touching},
	"POST /api/v1/sources/{sourceID}/change-over": {closed: touching},
	"PUT /api/v1/sources/{sourceID}/disk-copy":    {closed: touching},
	"DELETE /api/v1/sources/{sourceID}/disk-copy": {closed: touching},

	"POST /api/v1/folders":                  {closed: arranging},
	"PATCH /api/v1/folders/{folderID}":      {closed: arranging},
	"POST /api/v1/folders/{folderID}/trash": {closed: arranging},

	"/":                                                {closed: forPeople},
	"GET /api/v1/maps/config":                          {closed: forPeople},
	"GET /api/v1/setup":                                {closed: secret},
	"POST /api/v1/setup/administrator":                 {closed: secret},
	"POST /api/v1/onboarding/library":                  {closed: forPeople},
	"POST /api/v1/auth/login":                          {closed: secret},
	"GET /api/v1/auth/session":                         {closed: secret},
	"POST /api/v1/auth/logout":                         {closed: secret},
	"POST /api/v1/account/password":                    {closed: secret},
	"GET /api/v1/account/devices":                      {closed: secret},
	"POST /api/v1/account/devices/sign-out":            {closed: secret},
	"GET /api/v1/account/programs":                     {closed: secret},
	"POST /api/v1/account/programs":                    {closed: secret},
	"DELETE /api/v1/account/programs/{programID}":      {closed: secret},
	"POST /api/v1/admin/users":                         {closed: secret},
	"POST /api/v1/admin/users/{userID}/password":       {closed: secret},
	"PUT /api/v1/admin/users/{userID}/programs":        {closed: secret},
	"POST /api/v1/admin/users/{userID}/enable":         {closed: secret},
	"POST /api/v1/admin/users/{userID}/disable":        {closed: secret},
	"DELETE /api/v1/admin/settings/ai/providers/{key}": {closed: secret},
	"POST /api/v1/admin/settings/ai/providers":         {closed: secret},
	"PUT /api/v1/admin/settings/ai/providers/{key}":    {closed: secret},

	"POST /api/v1/connectors/nextcloud/flows":               {closed: signingIn},
	"DELETE /api/v1/connectors/nextcloud/flows/{flowID}":    {closed: signingIn},
	"POST /api/v1/connectors/nextcloud/flows/{flowID}/poll": {closed: signingIn},
	"DELETE /api/v1/connectors/nextcloud/{connectorID}":     {closed: signingIn},

	"PUT /api/v1/libraries/{libraryID}/search/models/{spaceID}": {closed: leaving},
	"PUT /api/v1/libraries/{libraryID}/consents/{provider}":     {closed: leaving},

	"GET /api/v1/libraries/{libraryID}/retention-policy":                {closed: forGood},
	"POST /api/v1/libraries/{libraryID}/retention-policy":               {closed: forGood},
	"GET /api/v1/gallery/assets/{assetID}/retention-hold":               {closed: forGood},
	"POST /api/v1/gallery/assets/{assetID}/retention-hold":              {closed: forGood},
	"GET /api/v1/gallery/assets/{assetID}/managed-purge":                {closed: forGood},
	"POST /api/v1/gallery/assets/{assetID}/managed-purge/confirmations": {closed: forGood},
	"POST /api/v1/gallery/assets/{assetID}/managed-purge/commands":      {closed: forGood},

	"GET /api/v1/sources/{sourceID}/processing/{purpose}/selection":           {closed: leaving},
	"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection":          {closed: leaving},
	"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection/preview":  {closed: leaving},
	"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection/activate": {closed: leaving},

	"GET /api/v1/health/live":   {closed: needsNoKey},
	"GET /api/v1/health/ready":  {closed: needsNoKey},
	"GET /api/v1/config/public": {closed: needsNoKey},
}

// changeScopes says what a program needs for each kind of change. One that is not
// here is refused.
var changeScopes = map[string]identity.Scope{
	"favourite":         identity.ScopeOrganise,
	"rating":            identity.ScopeOrganise,
	"caption":           identity.ScopeOrganise,
	"text":              identity.ScopeOrganise,
	"landmarks":         identity.ScopeOrganise,
	"add_tags":          identity.ScopeOrganise,
	"remove_tags":       identity.ScopeOrganise,
	"add_to_album":      identity.ScopeOrganise,
	"remove_from_album": identity.ScopeOrganise,
	"taken":             identity.ScopeCorrect,
	"location":          identity.ScopeCorrect,
	"trash":             identity.ScopeFiles,
	"restore":           identity.ScopeFiles,
}
