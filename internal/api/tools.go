package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// tools are those of the MCP server by their names, which the table of rights has too.
var tools = map[string]func(*visit, *mcp.Server, string){
	"find_photos":     offerTool(looks, "Lists photos, the newest first. sum_up_photos counts them.", findPhotos),
	"look_up":         offerTool(looks, "Finds the tags, albums, folders, places, people and cameras of the photos, each with its condition for a selection, and the faces of people.", lookUp),
	"sum_up_photos":   offerTool(looks, "Counts photos, all together or by month, tag, album or area.", sumUpPhotos),
	"get_photos":      offerTool(looks, "Says everything about up to 20 photos: date, place, camera, file, caption, description, text in it, landmarks, the people in it and where their faces are, tags, albums, and what you may do with them.", getPhotos),
	"view_photos":     offerTool(looks, "Shows up to 8 photos, or 24 faces.", viewPhotos),
	"download_photos": offerTool(looks, "Gives you the address of an original file, or of a ZIP file with several. Fetch it with the same Authorization header as this server.", downloadPhotos),
	"change_photos":   offerTool(changes, "Changes up to 10,000 photos in the same way. It goes on if you stop waiting. undo_change takes it back.", applyChange),
	"undo_change":     offerTool(changes, "Takes back one of your own changes, or lists them. What somebody has changed again since then stays.", undoChange),
	"change_album":    offerTool(changes, "Makes, changes, arranges or deletes an album. change_photos puts photos into one. undo_change takes each change back.", editAlbum),
	"change_people":   offerTool(changes, "Gives a name to a person in the photos or to a group of faces without one, says which faces are theirs and in which photos they are, hides them, or puts those together who are the same person. If you are not sure, it asks the people of the gallery and gives your reason. undo_change takes each step back.", decideAboutPeople),
	"next_photos":     offerTool(works, "Gives you photos to describe, and says how. You hand in the results with submit_results.", nextPhotos),
	"submit_results":  offerTool(works, "Stores what you have seen in the photos of a claim, and gives you the next ones.", submitResults),
	"keep_photos":     offerTool(worksAgain, "Keeps the photos of a claim for longer, or gives them back.", keepPhotos),
	"queue_status":    offerTool(looks, "Shows the queue of photos that wait for descriptions, and how far each entry is.", queueStatus),
	"queue_photos":    offerTool(changes, "Has photos described by an AI model. Without expected, it only counts them and shows some.", queuePhotos),
	"change_tag_list": offerTool(changes, "Shows the list of tags of a library, or makes, renames, describes, moves, hides and merges tags in it. change_photos gives them to photos.", changeTagList),
	"prepare_upload":  offerTool(works, "Gives you addresses to which you can send new photos, and says which files are in the gallery already. undo_change moves what you have sent to the trash.", prepareUpload),
	"check_folders":   offerTool(looks, "Lists the folders whose photos are in the gallery with how they are doing, and the places that have more folders: those on the server, and Nextcloud accounts.", checkFolders),
	"change_folder":   offerTool(changes, "Adds a folder with what is to stay out, changes what stays out, scans, or removes the folder from the gallery. Files are never touched. undo_change takes it back.", changeFolder),
	"check_setup":     offerTool(looks, "Says how far the set-up of the gallery is, what is missing or would suit this computer, and shows the settings, libraries and people.", checkSetup),
	"change_settings": offerTool(changes, "Changes settings of the whole gallery. What you leave out stays as it is. undo_change takes it back.", changeSettings),
	"change_library":  offerTool(changes, "Makes a library, or changes its settings and who may see it. undo_change takes it back, but a library stays.", changeLibrary),
	"change_queue":    offerTool(changes, "Changes, pauses or removes an entry of the queue, shows its results, and decides about tags that models have proposed.", changeEntry),
}

const (
	usualPage      = 50
	maximumDetails = 20
	maximumViewed  = 8
	maximumFaces   = 24
	maximumLarge   = 2
	maximumThings  = 200
	maximumAreas   = 60
	pictureQuality = 90
	// Codex gives up after a minute.
	maximumPictureWait = 25 * time.Second
)

// selection is a photolist.Selection as a model writes it.
type selection map[string]any

// text is the selection for an address.
func (selection selection) text() string {
	if selection == nil {
		return ""
	}
	text, _ := json.Marshal(selection) // it was JSON just now
	return string(text)
}

// shownPhoto is what a model needs to know of a photo in a list.
type shownPhoto struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Taken     *string    `json:"taken"`
	DayOnly   bool       `json:"day_only,omitempty"`
	Place     string     `json:"place,omitempty"`
	Favourite bool       `json:"favourite,omitempty"`
	Rating    int        `json:"rating,omitempty"`
	Trashed   *time.Time `json:"trashed,omitempty"`
}

type findInput struct {
	Selection selection `json:"selection,omitempty" jsonschema:"Which photos, as an object with one condition. Without it, all. {\"all\":[…]}, {\"any\":[…]} and {\"not\":…} combine others: {\"taken\":\"2024\"}, or \"2024-07\", \"2024-07-19\", \"2024-summer\"; {\"taken\":{\"from\":\"2024-07-19\",\"before\":\"2024-08-01\"}}; {\"tag\":\"ID\",\"below\":true}; {\"album\":\"ID\"}; {\"folder\":\"ID\",\"subfolders\":true}; {\"person\":\"ID\"}, or null for faces without a name; {\"place\":7}; {\"country\":\"PL\"}; {\"has\":\"place\"}, or \"people\", \"text\", \"caption\", \"date\", \"camera\", \"tag\", \"album\"; {\"camera\":\"X100V\"}, or a maker for all its cameras; {\"type\":\"raw\"}; {\"favourite\":\"mine\"}; {\"rating\":{\"min\":4}}; {\"words\":\"in names, captions, tags and descriptions\"}; {\"meaning\":\"a dog on a beach\",\"best\":100}, or \"good\":true instead of a number for those that fit well; {\"like\":\"ID\",\"best\":50}; {\"photos\":[\"ID\"]}; {\"trashed\":true}. look_up has the IDs."`
	Sort      string    `json:"sort,omitempty" jsonschema:"taken (the default), taken_oldest, added, added_oldest, name, album (by hand) or trashed"`
	After     string    `json:"after,omitempty" jsonschema:"next, from the page before"`
	Limit     int       `json:"limit,omitempty" jsonschema:"up to 200, otherwise 50"`
}

func findPhotos(visit *visit, input findInput) ([]mcp.Content, error) {
	query := url.Values{"limit": {strconv.Itoa(cmp.Or(input.Limit, usualPage))}}
	for name, value := range map[string]string{"selection": input.Selection.text(), "sort": input.Sort, "after": input.After} {
		if value != "" {
			query.Set(name, value)
		}
	}
	var page struct {
		Photos  []shownPhoto        `json:"photos"`
		Next    *string             `json:"next,omitempty"`
		Missing []map[string]string `json:"missing,omitempty"`
	}
	if err := visit.ask(http.MethodGet, "/api/v1/photos?"+query.Encode(), nil, &page); err != nil {
		return nil, err
	}
	return data(page)
}

type lookUpInput struct {
	Kind   string `json:"kind" jsonschema:"tag, album, folder, place, person, group (the largest groups of faces without a name, and questions whether two are the same person), small_group (those with one or two faces), uploader or camera"`
	Text   string `json:"text,omitempty" jsonschema:"part of the name, for the best ones. Without it: up to 200 albums, top folders, places or people, the 60 largest groups, and the most frequent ones of the others"`
	Folder string `json:"folder,omitempty" jsonschema:"ID of a folder, for the folders in it"`
	Person string `json:"person,omitempty" jsonschema:"ID of a person or group, for their most typical and their least certain faces, and for others who may be the same person. view_photos shows them"`
	After  string `json:"after,omitempty" jsonschema:"next from the answer before, for small groups"`
}

// thing is something that photos have in common.
type thing struct {
	Name string `json:"name"`
	// Photos is missing if there are more than anybody has counted.
	Photos    int       `json:"photos,omitempty"`
	Condition selection `json:"condition"`
}

func lookUp(visit *visit, input lookUpInput) ([]mcp.Content, error) {
	things := []thing{}
	switch {
	case input.Person != "", input.Kind == "group", input.Kind == "small_group", input.Kind == "person" && input.Text == "":
		return lookUpPeople(visit, input)
	case input.Folder != "":
		var folder photolist.Folder
		if err := visit.ask(http.MethodGet, "/api/v1/folders/"+url.PathEscape(input.Folder), nil, &folder); err != nil {
			return nil, err
		}
		for _, inside := range folder.Folders {
			things = append(things, folderThing(inside))
		}
	case input.Text == "" && input.Kind == "folder":
		var answer struct{ Folders []photolist.SourceFolder }
		if err := visit.ask(http.MethodGet, "/api/v1/folders", nil, &answer); err != nil {
			return nil, err
		}
		for _, folder := range answer.Folders {
			things = append(things, folderThing(folder.Subfolder))
		}
	case input.Text == "" && input.Kind == "album":
		var answer struct{ Albums []photolist.Album }
		if err := visit.ask(http.MethodGet, "/api/v1/albums", nil, &answer); err != nil {
			return nil, err
		}
		for _, album := range answer.Albums {
			things = append(things, thing{album.Name, album.Photos, selection{"album": album.ID}})
		}
	case input.Text == "" && input.Kind == "place":
		var answer struct{ Places []photolist.Town }
		if err := visit.ask(http.MethodGet, "/api/v1/photos/places", nil, &answer); err != nil {
			return nil, err
		}
		for _, town := range answer.Places {
			things = append(things, thing{town.Name + ", " + town.Country, town.Photos, selection{"place": town.ID}})
		}
	default:
		var answer struct {
			Suggestions []struct {
				Label     string
				Condition selection
				Photos    int
			}
		}
		query := url.Values{"kind": {input.Kind}, "text": {input.Text}}
		if err := visit.ask(http.MethodGet, "/api/v1/photos/suggestions?"+query.Encode(), nil, &answer); err != nil {
			return nil, err
		}
		for _, found := range answer.Suggestions {
			things = append(things, thing{found.Label, found.Photos, found.Condition})
		}
	}
	shown := min(len(things), maximumThings)
	return data(struct {
		Found []thing `json:"found"`
		// More is how many are left out.
		More int `json:"more,omitempty"`
	}{things[:shown], len(things) - shown})
}

func folderThing(folder photolist.Subfolder) thing {
	return thing{folder.Name, folder.Photos, selection{"folder": folder.ID, "subfolders": true}}
}

type sumUpInput struct {
	Selection selection `json:"selection,omitempty" jsonschema:"as for find_photos"`
	By        string    `json:"by,omitempty" jsonschema:"month, tag, album or area. Without it, only the number of all"`
}

func sumUpPhotos(visit *visit, input sumUpInput) ([]mcp.Content, error) {
	query := url.Values{}
	if input.Selection != nil {
		query.Set("selection", input.Selection.text())
	}
	var months photolist.Months
	if err := visit.ask(http.MethodGet, "/api/v1/photos/months?"+query.Encode(), nil, &months); err != nil {
		return nil, err
	}
	answer := struct {
		Photos int `json:"photos"`
		// Undated and Located are how many of them have no date, and a position.
		Undated int                 `json:"undated,omitempty"`
		Located int                 `json:"located,omitempty"`
		Months  map[string]int      `json:"months,omitempty"`
		Things  []thing             `json:"most_frequent,omitempty"`
		Missing []map[string]string `json:"missing,omitempty"`
	}{Photos: months.Undated.Photos, Missing: months.Missing}
	for _, month := range months.Months {
		answer.Photos += month.Photos
	}
	switch input.By {
	case "":
	case "month":
		answer.Undated, answer.Months = months.Undated.Photos, map[string]int{}
		for _, month := range months.Months {
			answer.Months[month.Month] = month.Photos
		}
	case "tag", "album":
		all := input.Selection
		if all == nil {
			all = selection{"all": []any{}}
		}
		var summary photolist.Summary
		if err := visit.ask(http.MethodPost, "/api/v1/photos/summary", map[string]any{"selection": all, "expected": answer.Photos}, &summary); err != nil {
			return nil, err
		}
		given := summary.Tags
		if input.By == "album" {
			given = summary.Albums
		}
		for _, one := range given {
			answer.Things = append(answer.Things, thing{one.Name, one.Photos, selection{input.By: one.ID}})
		}
	case "area":
		found, err := areas(visit, query)
		if err != nil {
			return nil, err
		}
		answer.Located = found.Photos
		for _, group := range found.Groups[:min(len(found.Groups), maximumAreas)] {
			answer.Things = append(answer.Things, thing{group.Photo.Place, group.Photos, selection{"place": map[string]float64{
				"west": group.Box[0], "south": group.Box[1], "east": group.Box[2], "north": group.Box[3]}}})
		}
	default:
		return nil, errors.New(`"by" has to be month, tag, album or area`)
	}
	return data(answer)
}

// areas looks at the map as closely as all photos still fit into about ten of its
// cells from one side to the other.
func areas(visit *visit, query url.Values) (photolist.Map, error) {
	look := func(zoom int) (found photolist.Map, err error) {
		query.Set("zoom", strconv.Itoa(zoom))
		err = visit.ask(http.MethodGet, "/api/v1/photos/map?"+query.Encode(), nil, &found)
		return found, err
	}
	world, err := look(0)
	if err != nil {
		return photolist.Map{}, err
	}
	west, south, east, north := 180.0, 90.0, -180.0, -90.0
	for _, group := range world.Groups {
		west, south = min(west, group.Box[0]), min(south, group.Box[1])
		east, north = max(east, group.Box[2]), max(north, group.Box[3])
	}
	return look(int(min(12, max(1, math.Log2(360/max(east-west, north-south, 0.01))))))
}

type getInput struct {
	Photos []string `json:"photos" jsonschema:"their IDs"`
}

func getPhotos(visit *visit, input getInput) ([]mcp.Content, error) {
	if len(input.Photos) == 0 || len(input.Photos) > maximumDetails {
		return nil, fmt.Errorf("name between 1 and %d photos", maximumDetails)
	}
	type details struct {
		photolist.Details
		Photo shownPhoto `json:"photo"`
	}
	answer := struct {
		Photos []details `json:"photos"`
		// Gone are those that do not exist, or that this person may not see.
		Gone []string `json:"gone,omitempty"`
	}{Photos: []details{}}
	for _, id := range input.Photos {
		var one details
		err := visit.ask(http.MethodGet, "/api/v1/photos/"+url.PathEscape(id), nil, &one)
		if refused, ok := errors.AsType[refusal](err); ok && refused.Code == "not_found" {
			answer.Gone = append(answer.Gone, id)
			continue
		}
		if err != nil {
			return nil, err
		}
		answer.Photos = append(answer.Photos, one)
	}
	return data(answer)
}

type viewInput struct {
	Photos []string `json:"photos,omitempty" jsonschema:"their IDs"`
	Faces  []string `json:"faces,omitempty" jsonschema:"or the IDs of faces, for a small picture of each"`
	Size   string   `json:"size,omitempty" jsonschema:"medium (768 pixels, the default), or large (2560 pixels) for small print, at most 2 photos"`
	Area   *area    `json:"area,omitempty" jsonschema:"Only this part of one photo, from its large picture. All four are between 0 and 1: {\"x\":0.5,\"y\":0,\"width\":0.5,\"height\":0.5} is the upper right quarter"`
}

// area is a part of a picture, as fractions of its width and height.
type area struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

func viewPhotos(visit *visit, input viewInput) ([]mcp.Content, error) {
	if len(input.Faces) > 0 {
		return viewFaces(visit, input)
	}
	large := input.Area != nil || input.Size == "large"
	switch {
	case input.Size != "" && input.Size != "medium" && input.Size != "large":
		return nil, errors.New(`"size" has to be medium or large`)
	case input.Area != nil && len(input.Photos) != 1:
		return nil, errors.New("name one photo to see a part of it")
	case len(input.Photos) == 0 || len(input.Photos) > maximumViewed || large && len(input.Photos) > maximumLarge:
		return nil, fmt.Errorf("name between 1 and %d photos, or up to %d large ones", maximumViewed, maximumLarge)
	}
	photos, err := previewsOf(visit, input.Photos, large)
	if err != nil {
		return nil, err
	}
	var content []mcp.Content
	for _, id := range input.Photos {
		index := slices.IndexFunc(photos, func(photo catalog.PreviewedPhoto) bool { return photo.AssetID == id })
		if index < 0 {
			content = append(content, &mcp.TextContent{Text: fmt.Sprintf("%q is gone, or you may not see it.", id)})
			continue
		}
		preview := photos[index].Previews.Medium
		if large {
			preview = photos[index].Previews.Large
		}
		if preview == nil {
			text := "The picture of " + id + " is still being made. Ask again in a moment."
			if photos[index].Previews.Failed {
				text = "There is no picture of " + id + ", because its file cannot be read."
			}
			content = append(content, &mcp.TextContent{Text: text})
			continue
		}
		picture, err := visit.fetch(http.MethodGet, "/api/v1/previews/"+preview.ID, nil)
		if err == nil && input.Area != nil {
			picture, err = cutOut(picture, *input.Area)
		}
		if err != nil {
			return nil, err
		}
		content = append(content, &mcp.TextContent{Text: id + ":"}, &mcp.ImageContent{Data: picture, MIMEType: "image/jpeg"})
	}
	return content, nil
}

// previewsOf asks for pictures that do not exist yet, and waits a while for them.
func previewsOf(visit *visit, ids []string, large bool) ([]catalog.PreviewedPhoto, error) {
	ctx := visit.request.Context()
	for given := time.Now().Add(maximumPictureWait); ; {
		var answer struct{ Photos []catalog.PreviewedPhoto }
		if err := visit.ask(http.MethodPost, "/api/v1/previews/requests", map[string]any{"asset_ids": ids, "large": large}, &answer); err != nil {
			return nil, err
		}
		if time.Now().After(given) || !slices.ContainsFunc(answer.Photos, func(photo catalog.PreviewedPhoto) bool {
			return !photo.Previews.Failed && (photo.Previews.Medium == nil || large && photo.Previews.Large == nil)
		}) {
			return answer.Photos, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// cutOut returns a part of a JPEG. It needs no process of its own like the files of people,
// because the gallery has made this picture itself, with at most 2560 pixels.
func cutOut(picture []byte, area area) ([]byte, error) {
	whole, err := jpeg.Decode(bytes.NewReader(picture))
	if err != nil {
		return nil, fmt.Errorf("read a picture: %w", err)
	}
	size := whole.Bounds()
	at := func(x, y float64) image.Point {
		return size.Min.Add(image.Pt(int(math.Round(x*float64(size.Dx()))), int(math.Round(y*float64(size.Dy())))))
	}
	part := image.Rectangle{Min: at(area.X, area.Y), Max: at(area.X+area.Width, area.Y+area.Height)}
	if !part.In(size) || part.Dx() < 16 || part.Dy() < 16 {
		return nil, errors.New("this area is not inside the picture, or too small")
	}
	cut, ok := whole.(interface {
		SubImage(image.Rectangle) image.Image
	})
	if !ok {
		return nil, errors.New("no part can be cut out of this picture")
	}
	var result bytes.Buffer
	err = jpeg.Encode(&result, cut.SubImage(part), &jpeg.Options{Quality: pictureQuality})
	return result.Bytes(), err
}

type downloadInput struct {
	Photos    []string  `json:"photos,omitempty" jsonschema:"their IDs"`
	Selection selection `json:"selection,omitempty" jsonschema:"or as for find_photos"`
	Expected  *int      `json:"expected,omitempty" jsonschema:"how many photos the selection has, from sum_up_photos"`
}

func downloadPhotos(visit *visit, input downloadInput) ([]mcp.Content, error) {
	gallery := visit.origin()
	if len(input.Photos) == 1 && input.Selection == nil {
		if !galleryUUIDPattern.MatchString(input.Photos[0]) {
			return nil, errors.New("a photo has no valid ID")
		}
		return []mcp.Content{&mcp.TextContent{Text: gallery + "/api/v1/gallery/assets/" + input.Photos[0] + "/original"}}, nil
	}
	var answer struct {
		Address     string
		Photos      int
		Bytes       int64
		Unavailable int
	}
	if err := visit.ask(http.MethodPost, "/api/v1/photos/archive", input, &answer); err != nil {
		return nil, err
	}
	if answer.Address == "" {
		return nil, errors.New("the source of these photos cannot be reached now")
	}
	text := fmt.Sprintf("%s%s\nA ZIP file with %d photos, %d bytes. The address works once, in the next %d minutes.",
		gallery, answer.Address, answer.Photos-answer.Unavailable, answer.Bytes, int(archiveWaits.Minutes()))
	if answer.Unavailable > 0 {
		text += fmt.Sprintf(" The source of %d more photos cannot be reached now.", answer.Unavailable)
	}
	return []mcp.Content{&mcp.TextContent{Text: text}}, nil
}
