package photolist

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

// nameKey is what lists sort by and search in. Two indexes contain it.
const nameKey = "lower(normalize(photo.name, NFC))"

// An origin is a source, or a library for the photos that the gallery keeps
// itself.
type origin struct {
	ID, LibraryID string
	// Kind is "gallery", "nextcloud" or "server".
	Kind string
	// OwnerID is the person whose source it is.
	OwnerID string
}

// A search is the SQL that finds the photos of a selection which one person may
// see, with its arguments.
type search struct {
	transaction pgx.Tx
	userID      string
	origins     []origin
	model       Model
	// serverFolder is that of the repository, for what shows the names of folders.
	serverFolder func(rootID string) string
	from         string
	// visible matches all photos that the person may see, and where those that are
	// also in the selection.
	visible, where string
	arguments      []any
	// missing are the conditions about something that is gone, or that this person
	// may not see. They match nothing.
	missing []map[string]string
	// smart are the smart albums in the selection, and those that they are made of.
	smart []string
	// private says that an album in the selection is private.
	private bool
	// rankings are the conditions by meaning in the last condition.
	rankings []ranking
	// plain are the conditions without a ranking in each "all" that also has one.
	plain map[string][]string
}

// maximumSmart keeps albums of albums of albums from becoming endless.
const (
	maximumSmart = 50
	errManySmart = InputError("the albums in this selection are made of too many others")
)

// originsOf returns the origins whose photos a person may see.
func originsOf(ctx context.Context, transaction pgx.Tx, userID string) ([]origin, error) {
	rows, _ := transaction.Query(ctx, `
		WITH mine AS (
			SELECT membership.library_id FROM carlina.users AS person
			JOIN carlina.library_memberships AS membership ON membership.user_id = person.user_id AND membership.state = 'active'
			WHERE person.user_id = $1::uuid AND person.state = 'active'
		)
		SELECT library_id::text, library_id::text, 'gallery', '' FROM mine
		UNION ALL
		SELECT source_binding.source_binding_id::text, source_binding.library_id::text,
			CASE source_binding.kind WHEN 'nextcloud_dav' THEN 'nextcloud' ELSE 'server' END, source_binding.created_by::text
		FROM mine JOIN carlina.source_bindings AS source_binding ON source_binding.library_id = mine.library_id
		JOIN `+access.SourceOwnerSQL+`
		WHERE `+access.PermittedSourceSQL, userID)
	origins, err := pgx.CollectRows(rows, pgx.RowToStructByPos[origin])
	if err != nil {
		return nil, fmt.Errorf("read what a person may see: %w", err)
	}
	return origins, nil
}

// Origins returns the values of origin_id in carlina.listed_photos that a person may
// see, for lists of other things than photos.
func Origins(ctx context.Context, transaction pgx.Tx, userID string) ([]string, error) {
	origins, err := originsOf(ctx, transaction, userID)
	ids := make([]string, len(origins))
	for index, origin := range origins {
		ids[index] = origin.ID
	}
	return ids, err
}

func newSearch(ctx context.Context, transaction pgx.Tx, repository *Repository, userID string, selection Selection) (*search, error) {
	origins, err := originsOf(ctx, transaction, userID)
	if err != nil {
		return nil, err
	}
	search := &search{
		transaction: transaction, model: repository.Model, serverFolder: repository.ServerFolder, userID: userID, origins: origins,
		from: "carlina.listed_photos AS photo", plain: map[string][]string{},
	}
	search.where = search.of(anyOrigin)
	if !selection.trash {
		search.where += " AND photo.trashed_at IS NULL"
	}
	search.visible = search.where
	if selection.matches != nil {
		return search.and(ctx, selection.matches)
	}
	return search, nil
}

// and returns a search for those of the photos that also meet a condition.
func (search search) and(ctx context.Context, matches condition) (*search, error) {
	search.arguments, search.rankings, search.plain = slices.Clone(search.arguments), nil, map[string][]string{}
	sql, err := matches(ctx, &search)
	if err == nil {
		sql, err = search.rank(ctx, sql)
	}
	if err != nil {
		return nil, err
	}
	search.where += " AND (" + sql + ")"
	return &search, nil
}

// query always plans anew, because the best plan depends on the arguments.
func (search *search) query(ctx context.Context, sql string, more ...any) (pgx.Rows, error) {
	arguments := slices.Concat([]any{pgx.QueryExecModeCacheDescribe}, search.arguments, more)
	return search.transaction.Query(ctx, sql, arguments...)
}

func (search *search) argument(value any) string {
	search.arguments = append(search.arguments, value)
	return "$" + strconv.Itoa(len(search.arguments))
}

// pattern looks for a word anywhere in a text.
func (search *search) pattern(word string) string {
	word = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(word)
	return "lower(normalize(" + search.argument("%"+word+"%") + "::text, NFC))"
}

func exists(table, condition string) string {
	return "EXISTS (SELECT FROM carlina." + table + " WHERE " + condition + ")"
}

func (search *search) gone(kind, id string) string {
	search.missing = append(search.missing, map[string]string{kind: id})
	return "FALSE"
}

// of matches the photos of some origins.
func (search *search) of(wanted func(origin) bool) string {
	return "photo.origin_id = ANY(" + search.argument(search.originIDs(wanted)) + "::uuid[])"
}

func (search *search) libraries() []string {
	return search.originIDs(func(origin origin) bool { return origin.ID == origin.LibraryID })
}

func (search *search) sources() []string {
	return search.originIDs(func(origin origin) bool { return origin.ID != origin.LibraryID })
}

func anyOrigin(origin) bool { return true }

func (search *search) originIDs(wanted func(origin) bool) []string {
	ids := []string{}
	for _, origin := range search.origins {
		if wanted(origin) {
			ids = append(ids, origin.ID)
		}
	}
	return ids
}

func (search *search) library(_ context.Context, id string) (string, error) {
	if !slices.Contains(search.libraries(), id) {
		return search.gone("library", id), nil
	}
	return search.of(func(origin origin) bool { return origin.LibraryID == id }), nil
}

func (search *search) folder(ctx context.Context, id string, subfolders bool) (string, error) {
	folders, err := search.ids(ctx, `
		WITH RECURSIVE below AS (
			SELECT folder_id FROM carlina.source_folders WHERE folder_id = $1::uuid AND source_binding_id = ANY($2::uuid[])
			UNION
			SELECT folder.folder_id FROM below JOIN carlina.source_folders AS folder ON $3 AND folder.parent_id = below.folder_id
		)
		SELECT folder_id::text FROM below`, id, search.sources(), subfolders)
	if err != nil || len(folders) == 0 {
		return search.gone("folder", id), err
	}
	if len(folders) == 1 { // so that the index gives them in the order of their names
		return "photo.folder_id IS NOT NULL AND photo.folder_id = " + search.argument(folders[0]) + "::uuid", nil
	}
	return search.inFolders(folders), nil
}

// inFolders says of every photo whether it is in one of some folders. Without the
// first half, the answer about a photo that the gallery keeps itself would be NULL,
// and {"not": …} would lose it.
func (search *search) inFolders(folders []string) string {
	if len(folders) == 0 {
		return "FALSE"
	}
	return "photo.folder_id IS NOT NULL AND photo.folder_id = ANY(" + search.argument(folders) + "::uuid[])"
}

func (search *search) album(ctx context.Context, id string) (string, error) {
	var library string
	var private bool
	var selection *string
	err := search.transaction.QueryRow(ctx, `
		SELECT album.library_id::text, album.private, album.selection::text FROM carlina.albums AS album
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = $3::uuid
		WHERE album.album_id = $1::uuid AND album.library_id = ANY($2::uuid[]) AND `+VisibleAlbumSQL, id, search.libraries(), search.userID).
		Scan(&library, &private, &selection)
	if errors.Is(err, pgx.ErrNoRows) {
		return search.gone("album", id), nil
	}
	if err != nil {
		return "", fmt.Errorf("read what a selection names: %w", err)
	}
	search.private = search.private || private
	if selection != nil {
		return smartAlbum(id, library, *selection)(ctx, search)
	}
	return exists("album_photos AS member", "member.asset_id = photo.asset_id AND member.album_id = "+search.argument(id)+"::uuid"), nil
}

// smartAlbum finds the photos of an album by its selection.
func smartAlbum(id, library, text string) condition {
	return func(ctx context.Context, search *search) (string, error) {
		if search.smart = append(search.smart, id); len(search.smart) > maximumSmart {
			return "", errManySmart
		}
		selection, err := ParseSelection(text)
		if err != nil {
			return "", err
		}
		before := len(search.rankings)
		matches, err := selection.matches(ctx, search)
		if err != nil {
			return "", err
		}
		matches = search.all(search.of(func(origin origin) bool { return origin.LibraryID == library }), matches)
		for index := before; index < len(search.rankings); index++ {
			ranking := &search.rankings[index]
			ranking.album = cmp.Or(ranking.album, library)
			// The best ones are not in the trash, also when the search around the album looks there.
			ranking.around = append(ranking.around, "photo.trashed_at IS NULL")
		}
		return matches, nil
	}
}

// tag finds the photos with a tag, and with all others of the same name. If a group of
// tags has that name too, the tags of the group are not below the tag.
func (search *search) tag(ctx context.Context, id string, below bool, origin string) (string, error) {
	tags, err := search.ids(ctx, `
		WITH tag AS MATERIALIZED (
			SELECT * FROM `+phototags.NamesSQL+` AS tag WHERE library_id = ANY($2::uuid[])
		), same AS MATERIALIZED (
			SELECT tag_id, depth FROM tag WHERE called IN (SELECT called FROM tag WHERE tag_id = $1::uuid)
		), top AS MATERIALIZED (
			SELECT tag_id FROM same WHERE depth > 0 OR tag_id = $1::uuid
		)
		SELECT tag_id::text FROM same
		UNION
		SELECT node_id::text FROM carlina.active_tags WHERE $3 AND ancestors && ARRAY(SELECT tag_id FROM top) AND library_id = ANY($2::uuid[])
		UNION
		SELECT keyword_id::text FROM carlina.file_keywords WHERE $3 AND ancestors && ARRAY(SELECT tag_id FROM top) AND library_id = ANY($2::uuid[])`,
		id, search.libraries(), below)
	if err != nil || len(tags) == 0 {
		return search.gone("tag", id), err
	}
	return search.tagged(tags, origin), nil
}

func (search *search) tagged(tags []string, origin string) string {
	return exists("photo_tags AS given", "given.asset_id = photo.asset_id AND given.tag_id = ANY("+search.argument(tags)+"::uuid[])"+origin)
}

func (search *search) uploader(_ context.Context, id string) (string, error) {
	uploads := "upload_intents AS upload"
	return exists(uploads, "upload.asset_id = photo.asset_id AND upload.actor_user_id = "+search.argument(id)+"::uuid") +
		" OR " + search.of(func(origin origin) bool { return origin.OwnerID == id }) +
		" AND NOT " + exists(uploads, "upload.asset_id = photo.asset_id"), nil
}

// mine asks for something that this person has said about a photo.
func (search *search) mine(condition string) string {
	return exists("asset_preference_states AS mine", "mine.asset_id = photo.asset_id AND mine.scope_kind = 'user' AND mine.scope_user_id = "+
		search.argument(search.userID)+"::uuid AND "+condition)
}

// shownPointSQL is what a person may know of the position in "location", as a
// member of the library ("membership"). Who may only know the area gets the
// middle of it, as on the map, so that trying out small boxes does not find the
// house. It is for positions that are not hidden.
const shownPointSQL = `CASE WHEN ` + exactSQL + ` THEN location.point
	ELSE ST_SetSRID(ST_Centroid(ST_GeomFromGeoHash(ST_GeoHash(location.point, 5))), 4326) END`

const (
	exactSQL     = `membership.location_precision = 'exact' AND location.release_policy = 'exact'`
	notHiddenSQL = `membership.location_precision <> 'hidden' AND location.release_policy <> 'hidden'`
)

// located asks for a photo with a position that this person may see. A condition
// about it looks at shown.point.
func (search *search) located(condition string) string {
	return `EXISTS (
		SELECT FROM carlina.asset_locations AS location
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = location.library_id AND membership.user_id = ` + search.argument(search.userID) + `::uuid
		CROSS JOIN LATERAL (SELECT ` + shownPointSQL + ` AS point) AS shown
		WHERE location.revision_id = photo.revision_id AND ` + notHiddenSQL + ` AND ` + condition + `)`
}

// These read the different values in an index one after the other, which takes a
// few milliseconds. DISTINCT would read all photos of the libraries $1.
const (
	usedPlacesSQL = `(
		SELECT mine.library_id, used.place_id FROM unnest($1::uuid[]) AS mine (library_id)
		CROSS JOIN LATERAL (
			WITH RECURSIVE used AS (
				SELECT min(place_id) AS place_id FROM carlina.asset_locations WHERE library_id = mine.library_id
				UNION ALL
				SELECT (SELECT min(place_id) FROM carlina.asset_locations WHERE library_id = mine.library_id AND place_id > used.place_id)
				FROM used WHERE used.place_id IS NOT NULL
			)
			SELECT place_id FROM used WHERE place_id IS NOT NULL
		) AS used)`
	camerasSQL = `(
		SELECT mine.library_id, used.model, used.maker FROM unnest($1::uuid[]) AS mine (library_id)
		CROSS JOIN LATERAL (
			WITH RECURSIVE used AS (
				(SELECT camera_model AS model, COALESCE(camera_make, '') AS maker FROM carlina.photo_details
				WHERE library_id = mine.library_id AND camera_model IS NOT NULL ORDER BY 1, 2 LIMIT 1)
				UNION ALL
				SELECT next.* FROM used CROSS JOIN LATERAL (
					SELECT camera_model, COALESCE(camera_make, '') FROM carlina.photo_details
					WHERE library_id = mine.library_id AND (camera_model, COALESCE(camera_make, '')) > (used.model, used.maker)
					ORDER BY 1, 2 LIMIT 1
				) AS next
			)
			SELECT * FROM used WHERE model <> ''
		) AS used)`
)

// camera matches the photos of a camera, by its model alone or with the maker, or
// those of all cameras of a maker.
func (search *search) camera(ctx context.Context, name string) (string, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT DISTINCT model, maker FROM `+camerasSQL+` AS camera WHERE lower($2) IN (lower(model), lower(maker), lower(concat_ws(' ', maker, model)))`, search.libraries(), name)
	var models, makers []string
	var model, maker string
	if _, err := pgx.ForEachRow(rows, []any{&model, &maker}, func() error {
		models, makers = append(models, model), append(makers, maker)
		return nil
	}); err != nil {
		return "", fmt.Errorf("read what a selection names: %w", err)
	}
	if len(models) == 0 {
		return search.gone("camera", name), nil
	}
	return search.takenWith(models, makers), nil
}

func (search *search) takenWith(models, makers []string) string {
	if len(models) == 0 {
		return "FALSE"
	}
	return exists("photo_details AS details", fmt.Sprintf(
		"details.revision_id = photo.revision_id AND (details.camera_model, COALESCE(details.camera_make, '')) IN (SELECT * FROM unnest(%s::text[], %s::text[]))",
		search.argument(models), search.argument(makers)))
}

// at matches the photos of some places. The condition is about "shown", which is
// what this person may know of a place, and the "region" of that. A photo in a
// town is also in its region.
func (search *search) at(ctx context.Context, condition string, values ...any) (string, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT used.library_id::text, used.place_id
		FROM `+usedPlacesSQL+` AS used
		JOIN carlina.library_memberships AS membership ON membership.library_id = used.library_id AND membership.user_id = $2::uuid
		JOIN carlina.places AS place ON place.place_id = used.place_id
		JOIN carlina.places AS shown ON shown.place_id = `+placenames.ShownPlaceSQL+`
		LEFT JOIN carlina.places AS region ON region.place_id = shown.region_id
		WHERE `+condition, append([]any{search.libraries(), search.userID}, values...)...)
	var libraries []string
	var places []int32
	var library string
	var place int32
	if _, err := pgx.ForEachRow(rows, []any{&library, &place}, func() error {
		libraries, places = append(libraries, library), append(places, place)
		return nil
	}); err != nil {
		return "", fmt.Errorf("read what a selection names: %w", err)
	}
	if len(places) == 0 {
		return "FALSE", nil
	}
	return exists("asset_locations AS location", fmt.Sprintf(
		"location.revision_id = photo.revision_id AND (location.library_id, location.place_id) IN (SELECT * FROM unnest(%s::uuid[], %s::integer[]))",
		search.argument(libraries), search.argument(places))), nil
}

// words looks into the name of the file, into captions and descriptions, and into the names of
// tags, places, countries, folders, albums and cameras. Months, seasons and years
// have to be written out. The names of people are left out, because somebody may
// have added all photos.
func (search *search) words(ctx context.Context, text string) (string, error) {
	parts := words(text)
	named := map[string][]thing{"date": everyDate()}
	for _, kind := range kinds {
		if slices.Contains([]string{"folder", "album", "camera"}, kind.name) {
			var err error
			if named[kind.name], err = kind.things(search, ctx); err != nil {
				return "", fmt.Errorf("read what words can name: %w", err)
			}
		}
	}
	for index, word := range parts {
		pattern := search.pattern(word)
		libraries := search.libraries()
		tags, err := search.ids(ctx, `
			SELECT node_id::text FROM carlina.active_tags
			WHERE library_id = ANY($1::uuid[]) AND strpos(lower(label), lower(normalize($2, NFC))) > 0
			UNION
			SELECT keyword_id::text FROM carlina.file_keywords
			WHERE library_id = ANY($1::uuid[]) AND strpos(lower(array_to_string(path, ' ')), lower(normalize($2, NFC))) > 0`, libraries, word)
		if err != nil {
			return "", err
		}
		typed := cmp.Or(placenames.Searchable(word), word) // so that a lone accent is not in every name
		at, err := search.at(ctx, `strpos(concat_ws(E'\n', shown.search, region.search), $3) > 0 OR shown.country = ANY(string_to_array($4, ' '))`,
			typed, strings.Join(countriesNamed(typed), " "))
		if err != nil {
			return "", err
		}
		keys := map[string][]string{}
		for kind, things := range named {
			for _, thing := range things {
				if !thing.source && (kind != "date" && strings.Contains(thing.search, typed) || strings.Contains(thing.inWords, " "+typed+" ")) {
					keys[kind] = append(keys[kind], thing.keys...)
				}
			}
		}
		var models, makers []string
		for _, key := range keys["camera"] {
			model, maker, _ := strings.Cut(key, "\n")
			models, makers = append(models, model), append(makers, maker)
		}
		parts[index] = "(" + strings.Join([]string{
			nameKey + " LIKE " + pattern,
			// PostgreSQL reads the corrections once for this, and not again for each result.
			exists("photo_descriptions AS seen", "seen.asset_id = photo.asset_id AND seen.revision_id = photo.revision_id AND seen.shown"+
				" AND carlina.searchable(seen.text) LIKE "+pattern+
				" AND (seen.asset_id, seen.detail) NOT IN (SELECT asset_id, detail FROM carlina.corrected_details)"),
			exists("photo_corrections AS said", "said.asset_id = photo.asset_id AND said.words LIKE "+pattern),
			exists("photo_details AS details", "details.revision_id = photo.revision_id AND COALESCE(details.description, details.title) IS NOT NULL"+
				" AND carlina.searchable(COALESCE(details.description, details.title)) LIKE "+pattern) + withoutCorrectionSQL("caption"),
			search.tagged(tags, ""), at, search.takenWith(models, makers),
			search.inFolders(keys["folder"]),
			exists("album_photos AS member", "member.asset_id = photo.asset_id AND member.album_id = ANY("+search.argument(keys["album"])+"::uuid[])"),
			"date_trunc('month', " + taken.column + ") = ANY(" + search.argument(months(keys["date"])) + "::timestamp[])" + taken.known,
		}, " OR ") + ")"
	}
	return strings.Join(parts, " AND "), nil
}

func (search *search) ids(ctx context.Context, sql string, arguments ...any) ([]string, error) {
	rows, _ := search.transaction.Query(ctx, sql, arguments...)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read what a selection names: %w", err)
	}
	return ids, nil
}
