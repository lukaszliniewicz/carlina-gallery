package photolist

import (
	"context"
	"strings"
)

// withoutCorrectionSQL is for what a model or a file says about a photo. The word of a
// person counts for more, also if they said that there is nothing.
func withoutCorrectionSQL(detail string) string {
	return " AND NOT " + exists("photo_corrections AS said", "said.asset_id = photo.asset_id AND said."+detail+" IS NOT NULL")
}

// things that a photo can have, whatever they are. What nobody has looked for yet is not
// there, so a photo without a face can be one in which the gallery has not looked.
var anything = map[string]func(search *search) string{
	"album": func(search *search) string {
		return exists(`album_photos AS member
			JOIN carlina.albums AS album USING (album_id)
			JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = `+search.argument(search.userID)+`::uuid`,
			"member.asset_id = photo.asset_id AND "+VisibleAlbumSQL)
	},
	"camera": func(*search) string {
		return exists("photo_details AS details", "details.revision_id = photo.revision_id AND details.camera_model <> ''")
	},
	// As the page of a photo shows it. What a model writes about a photo is no caption.
	"caption": func(*search) string {
		return exists("photo_corrections AS said", "said.asset_id = photo.asset_id AND said.caption <> ''") + " OR " +
			exists("photo_details AS details", "details.revision_id = photo.revision_id AND COALESCE(details.description, details.title) <> ''") + withoutCorrectionSQL("caption")
	},
	"date":   func(*search) string { return strings.TrimPrefix(taken.known, " AND ") },
	"people": func(*search) string { return exists("person_faces AS face", "face.asset_id = photo.asset_id") },
	"place":  func(search *search) string { return search.located("TRUE") },
	"tag":    func(*search) string { return exists("photo_tags AS given", "given.asset_id = photo.asset_id") },
	"text": func(*search) string {
		return exists("photo_corrections AS said", "said.asset_id = photo.asset_id AND said.text <> ''") + " OR " +
			exists("photo_descriptions AS seen", "seen.asset_id = photo.asset_id AND seen.revision_id = photo.revision_id AND seen.detail = 'text' AND seen.shown AND seen.text <> ''") +
			withoutCorrectionSQL("text")
	},
}

func (parser *parser) has(given fields) (condition, error) {
	var what string
	if err := given.take("has", &what); err != nil {
		return nil, err
	}
	find, known := anything[what]
	if !known {
		return nil, wrongValue("has")
	}
	// Everybody has other private albums, so a photo in no album is not the same for everybody.
	parser.mine = parser.mine || what == "album"
	return func(_ context.Context, search *search) (string, error) { return find(search), nil }, nil
}
