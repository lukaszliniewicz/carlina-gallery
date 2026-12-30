package photochanges

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// addTags gives photos tags of a person, unless they have them already. names can
// also be IDs.
type addTags struct {
	names []string
	// asBefore are IDs of tags that somebody has removed although an AI service or
	// the file says them. They come back as what they were.
	asBefore []string
	// insteadOf are IDs of tags that exclude others. If it is not empty, only a photo
	// that still has one of them gets the other one back.
	insteadOf []string
	// knownOnly refuses names that are no tag yet.
	knownOnly bool
	known     libraryTags
}

// removeTags takes away the tags of a person, and hides those that an AI service
// or the file says. It takes all tags of a name.
type removeTags struct {
	names []string
	known libraryTags
}

// libraryTags are the tags that a change means in each library.
type libraryTags map[string][]wantedTag

type wantedTag struct {
	// id is the tag that a photo gets.
	id string
	// same are all tags of that name, also those of files. For people they are one.
	same []string
	// made says that there was no such tag before.
	made bool
}

func (tagging *addTags) rules() rules    { return rules{photos: 1000, who: contributors} }
func (tagging *removeTags) rules() rules { return rules{photos: 1000, who: contributors} }

// unknown says what to do about a name that is no tag of a library.
type unknown int

const (
	ignoreUnknown unknown = iota
	refuseUnknown
	addUnknown
)

func (tagging *addTags) prepare(ctx context.Context, service *Service, actor Actor, ids []string) (err error) {
	others := addUnknown
	if tagging.knownOnly {
		others = refuseUnknown
	}
	tagging.known, err = service.findTags(ctx, actor, ids, tagging.names, others)
	return err
}

func (tagging *removeTags) prepare(ctx context.Context, service *Service, actor Actor, ids []string) (err error) {
	tagging.known, err = service.findTags(ctx, actor, ids, tagging.names, ignoreUnknown)
	return err
}

// findTags says what names and IDs mean in the libraries of the photos. An ID
// stands for its name in every other library. To add a tag, one of that name is
// enough, and a new one is made if this person may do it.
func (service *Service) findTags(ctx context.Context, actor Actor, ids, names []string, others unknown) (libraryTags, error) {
	roles, err := service.lists.Libraries(ctx, actor.UserID, ids)
	if err != nil {
		return nil, err
	}
	known := libraryTags{}
	for library, role := range roles {
		if role != "viewer" {
			known[library] = []wantedTag{}
		}
	}
	for _, name := range names {
		name = norm.NFC.String(strings.TrimSpace(name))
		id := ""
		if isID(name) {
			id = strings.ToLower(name)
			err := service.pool.QueryRow(ctx, `
				SELECT tag.name FROM `+phototags.NamesSQL+` AS tag JOIN carlina.library_memberships AS membership USING (library_id)
				WHERE tag.tag_id = $1::uuid AND membership.user_id = $2::uuid AND membership.state = 'active'`, id, actor.UserID).Scan(&name)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, photolist.ErrNotFound
			}
			if err != nil {
				return nil, err
			}
		}
		for library := range known {
			wanted, err := service.tagNamed(ctx, library, name, id)
			if err != nil {
				return nil, err
			}
			if others != ignoreUnknown && wanted.id == "" {
				if role := roles[library]; others == refuseUnknown || role != "owner" && role != "manager" {
					delete(known, library)
					continue
				}
				if wanted.id, wanted.made, err = service.newTag(ctx, actor, library, name); err != nil {
					return nil, err
				}
				wanted.same = append(wanted.same, wanted.id)
			}
			known[library] = append(known[library], wanted)
		}
	}
	return known, nil
}

// Tag returns the tag of a name or an ID in each library of the photos in which the
// person may give them tags. If a library has none, it gets a new one, or is left
// out if this person may not make tags there, or if there are to be no new ones.
func (service *Service) Tag(ctx context.Context, actor Actor, ids []string, name string, knownOnly bool) (tags map[string]string, made bool, err error) {
	others := addUnknown
	if knownOnly {
		others = refuseUnknown
	}
	known, err := service.findTags(ctx, actor, ids, []string{name}, others)
	tags = map[string]string{}
	for library, wanted := range known {
		tags[library], made = wanted[0].id, made || wanted[0].made
	}
	return tags, made, err
}

// tagNamed finds the tags of a name in a library. A photo can get the one that
// somebody has asked for by its ID, or one that is still offered.
func (service *Service) tagNamed(ctx context.Context, library, name, id string) (wantedTag, error) {
	rows, _ := service.pool.Query(ctx, `
		SELECT tag_id::text, NOT from_file AND (NOT deprecated OR tag_id::text = $3) FROM `+phototags.NamesSQL+` AS tag
		WHERE library_id = $1::uuid AND called = lower(normalize($2, NFC))
		ORDER BY tag_id::text = $3 DESC, name = $2 DESC, depth, tag_id`, library, name, id)
	var wanted wantedTag
	var found string
	var usable bool
	_, err := pgx.ForEachRow(rows, []any{&found, &usable}, func() error {
		if wanted.same = append(wanted.same, found); usable && wanted.id == "" {
			wanted.id = found
		}
		return nil
	})
	return wanted, err
}

// newTag adds a tag to the group for what is in a photo, unless somebody else has just
// done that.
func (service *Service) newTag(ctx context.Context, actor Actor, library, name string) (id string, made bool, err error) {
	id, made, err = service.tags.Create(ctx, tags.Actor(actor), library, "subject", name)
	if errors.Is(err, tags.ErrInvalidInput) {
		return "", false, photolist.InputError(fmt.Sprintf("%.80q cannot be a tag. A name has at most 160 letters, and a library at most 512 tags", name))
	}
	return id, made, err
}

// photoTags are the tags of one photo.
type photoTags struct {
	// own are those that people have given it.
	own map[string]bool
	// shown are those that it has, whoever says so.
	shown map[string]bool
	// said are those of an AI service or the file, also if they are hidden.
	said map[string]bool
	// hidden are those that people have removed although somebody says them.
	hidden []string
}

func (tagging *addTags) apply(ctx context.Context, batch *batch) error {
	groups, err := batch.singleTags(ctx, tagging.known)
	if err != nil {
		return err
	}
	return batch.changeTags(ctx, tagging.known, func(photo photolist.Seen, now *photoTags) (undo []map[string]any) {
		var added, back, insteadOf []string
		chosen, before := map[string]bool{}, maps.Clone(now.own)
		for _, id := range tagging.asBefore {
			if index := slices.Index(now.hidden, id); index >= 0 {
				now.hidden, added = slices.Delete(now.hidden, index, index+1), append(added, id)
			}
		}
		for _, wanted := range tagging.known[photo.Library] {
			id, group := wanted.id, groups[wanted.id]
			if now.own[id] || chosen[group] || slices.ContainsFunc(wanted.same, func(same string) bool { return before[same] || now.shown[same] }) {
				continue
			}
			replaced := ""
			if group != "" {
				chosen[group] = true
				for other := range now.own {
					if groups[other] == group {
						replaced = other
					}
				}
			}
			if group != "" && len(tagging.insteadOf) > 0 && !slices.Contains(tagging.insteadOf, replaced) {
				continue
			}
			// The program has only removed the tag, so somebody else has chosen this one since.
			if batch.undoing != "" && len(tagging.insteadOf) == 0 && replaced != "" {
				continue
			}
			now.own[id] = true
			if replaced == "" {
				added = append(added, id)
				continue
			}
			delete(now.own, replaced)
			back, insteadOf = append(back, replaced), append(insteadOf, id)
		}
		if len(added) > 0 {
			undo = append(undo, map[string]any{"remove_tags": sortedOnce(added)})
		}
		if len(back) > 0 {
			undo = append(undo, map[string]any{"add_tags": sortedOnce(back), "instead_of": sortedOnce(insteadOf)})
		}
		return undo
	})
}

func (tagging *removeTags) apply(ctx context.Context, batch *batch) error {
	return batch.changeTags(ctx, tagging.known, func(photo photolist.Seen, now *photoTags) []map[string]any {
		own, said := []string{}, []string{}
		for _, wanted := range tagging.known[photo.Library] {
			for _, id := range wanted.same {
				wasOwn := now.own[id]
				if wasOwn {
					delete(now.own, id)
					own = append(own, id)
				}
				// If a program has given the tag, an AI service may have said the same since,
				// or the file may have got a keyword of that name.
				stays := batch.undoing != "" && (wasOwn || !slices.Contains(tagging.names, id))
				if (now.shown[id] || wasOwn) && now.said[id] && !slices.Contains(now.hidden, id) && !stays {
					now.hidden = append(now.hidden, id)
					said = append(said, id)
				}
			}
		}
		if len(own)+len(said) == 0 {
			return nil
		}
		undo := map[string]any{"add_tags": own}
		if len(said) > 0 {
			undo["as_before"] = said
		}
		return []map[string]any{undo}
	})
}

func sortedOnce(ids []string) []string {
	slices.Sort(ids)
	return slices.Compact(ids)
}

// singleTags returns the group of tags of which a photo can only have one, for
// example whether it is a photo or a drawing.
func (batch *batch) singleTags(ctx context.Context, known libraryTags) (map[string]string, error) {
	rows, _ := batch.Query(ctx, `
		SELECT tag.node_id::text, tag.facet FROM carlina.active_tags AS tag
		JOIN carlina.taxonomy_stable_nodes AS facet ON facet.library_id = tag.library_id AND facet.node_key = tag.facet
		WHERE tag.library_id = ANY($1::uuid[]) AND facet.root_cardinality = 'single'`, slices.Collect(maps.Keys(known)))
	groups := map[string]string{}
	var id, group string
	_, err := pgx.ForEachRow(rows, []any{&id, &group}, func() error {
		groups[id] = group
		return nil
	})
	return groups, err
}

// changeTags lets a function change the tags of each photo. It returns what takes
// that back, or nothing if the photo stays as it is. A photo of a library that is
// not in known is refused, because the person may not make the tag there.
func (batch *batch) changeTags(ctx context.Context, known libraryTags, change func(photolist.Seen, *photoTags) []map[string]any) error {
	now, err := batch.readTags(ctx)
	if err != nil {
		return err
	}
	var ids, hiding []string
	var hidden []*string
	own := map[string][]string{}
	for _, photo := range batch.photos {
		if _, ok := known[photo.Library]; !ok {
			batch.refuse(photo.ID, NewTag)
			continue
		}
		given := now[photo.ID]
		ownBefore, hiddenBefore := maps.Clone(given.own), slices.Clone(given.hidden)
		undo := change(photo, given)
		if undo == nil {
			batch.unchanged++
			continue
		}
		batch.done(photo.ID, undo...)
		ids = append(ids, photo.ID)
		if !maps.Equal(given.own, ownBefore) {
			own[photo.ID] = slices.Collect(maps.Keys(given.own))
		}
		if !slices.Equal(given.hidden, hiddenBefore) {
			hiding, hidden = append(hiding, photo.ID), append(hidden, new("{"+strings.Join(given.hidden, ",")+"}"))
		}
	}
	if len(own) > 0 {
		if err := batch.writeTags(ctx, own); err != nil {
			return err
		}
	}
	if err := batch.correct(ctx, "hidden_tags", "uuid[]", hiding, hidden); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	return phototags.Refresh(ctx, batch.Tx, ids)
}

func (batch *batch) readTags(ctx context.Context) (map[string]*photoTags, error) {
	rows, _ := batch.Query(ctx, `
		SELECT asset.asset_id::text,
			ARRAY(SELECT member.node_id::text FROM carlina.user_tag_states AS state
				JOIN carlina.user_tag_revision_members AS member ON member.user_tag_revision_id = state.active_user_tag_revision_id
				WHERE state.asset_id = asset.asset_id),
			ARRAY(SELECT tag_id::text FROM carlina.photo_tags WHERE asset_id = asset.asset_id),
			ARRAY(SELECT unnest(seen.tag_ids)::text FROM carlina.photo_descriptions AS seen
				WHERE seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id AND seen.detail = 'tags' AND seen.shown
				UNION ALL SELECT keyword_id::text FROM carlina.revision_keywords WHERE revision_id = asset.current_revision_id),
			ARRAY(SELECT unnest(hidden_tags)::text FROM carlina.photo_corrections WHERE asset_id = asset.asset_id)
		FROM carlina.assets AS asset WHERE asset.asset_id = ANY($1::uuid[])`, batch.ids())
	found := map[string]*photoTags{}
	var id string
	var own, shown, said, hidden []string
	_, err := pgx.ForEachRow(rows, []any{&id, &own, &shown, &said, &hidden}, func() error {
		found[id] = &photoTags{setOf(own), setOf(shown), setOf(said), slices.Clone(hidden)}
		return nil
	})
	return found, err
}

func setOf(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// writeTags gives photos exactly these tags of people. The tags of an entry in the
// history have to be there before the entry.
func (batch *batch) writeTags(ctx context.Context, own map[string][]string) error {
	rows, _ := batch.Query(ctx, `SELECT gen_random_uuid()::text FROM generate_series(1, $1)`, len(own))
	entries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	ids := slices.Collect(maps.Keys(own))
	var within, given []string
	for index, id := range ids {
		for _, tag := range own[id] {
			within, given = append(within, entries[index]), append(given, tag)
		}
	}
	arguments := batch.named(pgx.NamedArgs{"photos": ids, "entries": entries, "within": within, "given": given})
	// Nobody changes the tags of a library until this is done.
	for _, statement := range []string{`
		SELECT FROM carlina.taxonomy_states WHERE library_id IN (SELECT library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[]))
		ORDER BY library_id FOR SHARE`, `
		INSERT INTO carlina.user_tag_states (asset_id, library_id)
		SELECT asset_id, library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[])
		ON CONFLICT DO NOTHING`, `
		INSERT INTO carlina.user_tag_revision_members (user_tag_revision_id, asset_id, library_id, node_id)
		SELECT entry.id, asset.asset_id, asset.library_id, given.tag_id
		FROM unnest(@within::uuid[], @given::uuid[]) AS given (entry_id, tag_id)
		JOIN unnest(@photos::uuid[], @entries::uuid[]) AS entry (asset_id, id) ON entry.id = given.entry_id
		JOIN carlina.assets AS asset ON asset.asset_id = entry.asset_id`, `
		INSERT INTO carlina.user_tag_revisions (user_tag_revision_id, asset_id, library_id, observed_revision_id, generation,
			taxonomy_version_id, taxonomy_generation, supersedes_revision_id, ` + entryColumns + `)
		SELECT entry.id, asset.asset_id, asset.library_id, asset.current_revision_id, state.generation + 1,
			taxonomy.active_taxonomy_version_id, taxonomy.generation, state.head_user_tag_revision_id, ` + entryValues + `
		FROM unnest(@photos::uuid[], @entries::uuid[]) AS entry (asset_id, id)
		JOIN carlina.assets AS asset ON asset.asset_id = entry.asset_id
		JOIN carlina.user_tag_states AS state ON state.asset_id = entry.asset_id
		JOIN carlina.taxonomy_states AS taxonomy ON taxonomy.library_id = asset.library_id`, `
		UPDATE carlina.user_tag_states AS state SET generation = state.generation + 1, head_user_tag_revision_id = entry.id,
			active_user_tag_revision_id = entry.id, updated_at = clock_timestamp()
		FROM unnest(@photos::uuid[], @entries::uuid[]) AS entry (asset_id, id) WHERE state.asset_id = entry.asset_id`,
	} {
		if _, err := batch.Exec(ctx, statement, arguments); err != nil {
			return err
		}
	}
	return nil
}
