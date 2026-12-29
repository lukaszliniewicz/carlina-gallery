package api

import "github.com/lukaszliniewicz/carlina-gallery/internal/identity"

// right says what a program needs for an address, and which tool is for it.
type right struct {
	// scopes of which one is enough. Without any, the address is closed.
	scopes []identity.Scope
	tool   string
	// closed says why programs do not get in.
	closed string
}

func by(tool string, scopes ...identity.Scope) right { return right{scopes: scopes, tool: tool} }

const (
	// notYet closes what programs will be able to do as soon as there is a tool for
	// it that says what it has changed, and a way back.
	notYet = "programs cannot do this yet"

	forPeople  = "this is for a person, in a browser"
	secret     = "passwords, keys and accounts are for a person, in a browser"
	forGood    = "a person decides what is gone for good"
	leaving    = "a person decides which photos may leave the house"
	signingIn  = "signing in to Nextcloud needs a person, in a browser"
	ownKeys    = "this has keys of its own"
	goesAway   = "the queue of descriptions replaces this"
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
	"GET /api/v1/photos/suggestions": by("look_up", identity.ScopeView),
	"GET /api/v1/photos/places":      by("look_up", identity.ScopeView),
	"GET /api/v1/folders":            by("look_up", identity.ScopeView),
	"GET /api/v1/folders/{folderID}": by("look_up", identity.ScopeView),
	"GET /api/v1/albums":             by("look_up", identity.ScopeView),

	"GET /api/v1/previews/{previewID}": by("view_photos", identity.ScopePictures),
	"POST /api/v1/previews/requests":   by("view_photos", identity.ScopePictures),

	"GET /api/v1/gallery/assets/{assetID}/original": by("download_photos", identity.ScopeOriginals),
	"POST /api/v1/photos/archive":                   by("download_photos", identity.ScopeOriginals),
	"GET /api/v1/photos/archive/{token}":            by("download_photos", identity.ScopeOriginals),

	// changeScopes says which of them a change needs.
	"POST /api/v1/photos/changes": by("change_photos", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles),

	// Only what the program itself has changed.
	"GET /api/v1/changes":                  by("undo_change", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles, identity.ScopeTagList),
	"POST /api/v1/changes/{changeID}/undo": by("undo_change", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles, identity.ScopeTagList),

	"POST /api/v1/albums":                 by("change_album", identity.ScopeOrganise),
	"PATCH /api/v1/albums/{albumID}":      by("change_album", identity.ScopeOrganise),
	"DELETE /api/v1/albums/{albumID}":     by("change_album", identity.ScopeOrganise),
	"POST /api/v1/albums/{albumID}/order": by("change_album", identity.ScopeOrganise),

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

	"GET /api/v1/photos/labels":                                                    {closed: notYet},
	"GET /api/v1/places":                                                           {closed: notYet},
	"GET /api/v1/albums/{albumID}":                                                 {closed: notYet},
	"POST /api/v1/gallery/assets/{assetID}/deep-zoom/prepare":                      {closed: notYet},
	"GET /api/v1/gallery/assets/{assetID}/deep-zoom/info.json":                     {closed: notYet},
	"GET /api/v1/gallery/assets/{assetID}/deep-zoom/{region}/{size}/0/default.jpg": {closed: notYet},
	"GET /api/v1/photos/trash/problems":                                            {closed: notYet},
	"DELETE /api/v1/gallery/assets/{assetID}/deep-zoom/cache":                      {closed: notYet},
	"POST /api/v1/uploads/{uploadID}/cancel":                                       {closed: notYet},
	"GET /api/v1/connectors":                                                       {closed: notYet},
	"POST /api/v1/connectors/nextcloud/{connectorID}/directories":                  {closed: notYet},
	"GET /api/v1/sources":                                                          {closed: notYet},
	"POST /api/v1/sources":                                                         {closed: notYet},
	"DELETE /api/v1/sources/{sourceID}":                                            {closed: notYet},
	"GET /api/v1/sources/local-roots":                                              {closed: notYet},
	"POST /api/v1/sources/local-roots/{rootID}/directories":                        {closed: notYet},
	"GET /api/v1/sources/{sourceID}/failed":                                        {closed: notYet},
	"POST /api/v1/sources/{sourceID}/retry":                                        {closed: notYet},
	"POST /api/v1/sources/{sourceID}/scan":                                         {closed: notYet},
	"GET /api/v1/sources/{sourceID}/selection":                                     {closed: notYet},
	"POST /api/v1/sources/{sourceID}/selection":                                    {closed: notYet},
	"POST /api/v1/sources/{sourceID}/selection/preview":                            {closed: notYet},
	"POST /api/v1/sources/{sourceID}/selection/{policyID}/activate":                {closed: notYet},
	"POST /api/v1/sources/{sourceID}/selection/activations/{workID}/cancel":        {closed: notYet},
	"GET /api/v1/libraries/{libraryID}/time-zone":                                  {closed: notYet},
	"PUT /api/v1/libraries/{libraryID}/time-zone":                                  {closed: notYet},
	"GET /api/v1/libraries/{libraryID}/search":                                     {closed: notYet},
	"PUT /api/v1/libraries/{libraryID}/search":                                     {closed: notYet},
	"PUT /api/v1/libraries/{libraryID}/search/models/{spaceID}":                    {closed: notYet},
	"POST /api/v1/libraries/{libraryID}/search/retry":                              {closed: notYet},
	"GET /api/v1/admin/users":                                                      {closed: notYet},
	"GET /api/v1/admin/libraries":                                                  {closed: notYet},
	"POST /api/v1/admin/libraries":                                                 {closed: notYet},
	"PUT /api/v1/libraries/{libraryID}/name":                                       {closed: notYet},
	"PUT /api/v1/admin/libraries/{libraryID}/members/{userID}":                     {closed: notYet},
	"DELETE /api/v1/admin/libraries/{libraryID}/members/{userID}":                  {closed: notYet},
	"GET /api/v1/admin/settings/ai":                                                {closed: notYet},
	"GET /api/v1/admin/settings/ai/search":                                         {closed: notYet},
	"PUT /api/v1/admin/settings/ai/search":                                         {closed: notYet},
	"DELETE /api/v1/admin/settings/ai/providers/{key}":                             {closed: notYet},
	"POST /api/v1/admin/settings/ai/providers/{key}/check":                         {closed: notYet},
	"GET /api/v1/admin/settings/importing":                                         {closed: notYet},
	"PUT /api/v1/admin/settings/importing":                                         {closed: notYet},
	"GET /api/v1/admin/settings/map":                                               {closed: notYet},
	"PUT /api/v1/admin/settings/map":                                               {closed: notYet},
	"GET /api/v1/admin/settings/nextcloud":                                         {closed: notYet},
	"PUT /api/v1/admin/settings/nextcloud":                                         {closed: notYet},
	"POST /api/v1/admin/settings/nextcloud/test":                                   {closed: notYet},
	"GET /api/v1/admin/settings/previews":                                          {closed: notYet},
	"PUT /api/v1/admin/settings/previews":                                          {closed: notYet},
	"POST /api/v1/admin/settings/previews/retry":                                   {closed: notYet},
	"POST /api/v1/admin/settings/previews/remake":                                  {closed: notYet},
	"GET /api/v1/admin/settings/faces":                                             {closed: notYet},
	"PUT /api/v1/admin/settings/faces":                                             {closed: notYet},
	"POST /api/v1/admin/settings/faces/retry":                                      {closed: notYet},
	"DELETE /api/v1/admin/settings/faces":                                          {closed: forGood},

	"/":                                             {closed: forPeople},
	"GET /api/v1/maps/config":                       {closed: forPeople},
	"GET /api/v1/setup":                             {closed: secret},
	"POST /api/v1/setup/administrator":              {closed: secret},
	"POST /api/v1/onboarding/library":               {closed: forPeople},
	"POST /api/v1/auth/login":                       {closed: secret},
	"GET /api/v1/auth/session":                      {closed: secret},
	"POST /api/v1/auth/logout":                      {closed: secret},
	"POST /api/v1/account/password":                 {closed: secret},
	"GET /api/v1/account/devices":                   {closed: secret},
	"POST /api/v1/account/devices/sign-out":         {closed: secret},
	"GET /api/v1/account/programs":                  {closed: secret},
	"POST /api/v1/account/programs":                 {closed: secret},
	"DELETE /api/v1/account/programs/{programID}":   {closed: secret},
	"POST /api/v1/admin/users":                      {closed: secret},
	"POST /api/v1/admin/users/{userID}/password":    {closed: secret},
	"PUT /api/v1/admin/users/{userID}/programs":     {closed: secret},
	"POST /api/v1/admin/users/{userID}/enable":      {closed: secret},
	"POST /api/v1/admin/users/{userID}/disable":     {closed: secret},
	"POST /api/v1/admin/settings/ai/providers":      {closed: secret},
	"PUT /api/v1/admin/settings/ai/providers/{key}": {closed: secret},

	"POST /api/v1/connectors/nextcloud/flows":               {closed: signingIn},
	"DELETE /api/v1/connectors/nextcloud/flows/{flowID}":    {closed: signingIn},
	"POST /api/v1/connectors/nextcloud/flows/{flowID}/poll": {closed: signingIn},
	"DELETE /api/v1/connectors/nextcloud/{connectorID}":     {closed: signingIn},

	"GET /api/v1/libraries/{libraryID}/consents":            {closed: notYet},
	"PUT /api/v1/libraries/{libraryID}/consents/{provider}": {closed: leaving},

	"GET /api/v1/libraries/{libraryID}/retention-policy":                {closed: forGood},
	"POST /api/v1/libraries/{libraryID}/retention-policy":               {closed: forGood},
	"GET /api/v1/gallery/assets/{assetID}/retention-hold":               {closed: forGood},
	"POST /api/v1/gallery/assets/{assetID}/retention-hold":              {closed: forGood},
	"GET /api/v1/gallery/assets/{assetID}/managed-purge":                {closed: forGood},
	"POST /api/v1/gallery/assets/{assetID}/managed-purge/confirmations": {closed: forGood},
	"POST /api/v1/gallery/assets/{assetID}/managed-purge/commands":      {closed: forGood},

	"POST /api/v1/analysis/{operation}":                                       {closed: ownKeys},
	"POST /api/v1/libraries/{libraryID}/analysis/eligible-assets":             {closed: goesAway},
	"GET /api/v1/libraries/{libraryID}/analysis/options":                      {closed: goesAway},
	"GET /api/v1/libraries/{libraryID}/analysis/runs":                         {closed: goesAway},
	"POST /api/v1/libraries/{libraryID}/analysis/runs":                        {closed: goesAway},
	"GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}":                 {closed: goesAway},
	"POST /api/v1/libraries/{libraryID}/analysis/runs/{runID}/cancel":         {closed: goesAway},
	"GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}/manifest":        {closed: goesAway},
	"GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}/results":         {closed: goesAway},
	"GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}/search":          {closed: goesAway},
	"GET /api/v1/sources/{sourceID}/processing/{purpose}/selection":           {closed: goesAway},
	"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection":          {closed: goesAway},
	"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection/preview":  {closed: goesAway},
	"POST /api/v1/sources/{sourceID}/processing/{purpose}/selection/activate": {closed: goesAway},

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
