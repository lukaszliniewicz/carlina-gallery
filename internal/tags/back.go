package tags

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
)

// wayBack is what the log knows about the tags that a program has changed.
type wayBack struct {
	Library string    `json:"library"`
	Tags    []changed `json:"tags"`
	entry   changelog.Entry
}

// changed is a tag before and after a change. A new one has no Before.
type changed struct {
	Before *TaxonomyNode `json:"before"`
	After  TaxonomyNode  `json:"after"`
}

// log writes down what a program has done with a tag. For a person it does nothing.
func log(ctx context.Context, transaction pgx.Tx, actor Actor, input TaxonomyInput, id string, before, after []TaxonomyNode) error {
	var program bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT FROM carlina.programs WHERE session_id = $1::uuid)`, actor.SessionID).Scan(&program); err != nil || !program {
		return err
	}
	earlier, names := map[string]TaxonomyNode{}, map[string]string{}
	for _, node := range before {
		earlier[node.ID], names[node.ID] = node, node.Label
	}
	back := wayBack{Library: input.LibraryID}
	for _, node := range after {
		was, known := earlier[node.ID]
		switch {
		case !known:
			back.Tags = append(back.Tags, changed{nil, node})
		case was != node:
			back.Tags = append(back.Tags, changed{&was, node})
		}
	}
	if len(back.Tags) == 0 {
		return nil
	}
	change := map[string]string{"what": "changed", "name": cmp.Or(names[id], back.Tags[0].After.Label), "how": string(input.Operation)}
	switch input.Operation {
	case TaxonomyCreate:
		change = map[string]string{"what": "created", "name": input.Label}
	case TaxonomyRename:
		change["to"] = input.Label
	case TaxonomyMove, TaxonomyMerge:
		change["to"] = names[input.ParentNodeID]
	}
	step, err := json.Marshal(back)
	if err != nil {
		return err
	}
	return changelog.Write(ctx, transaction, changelog.Actor{UserID: actor.UserID, ProgramID: actor.SessionID}, changelog.Entry{
		About: changelog.Tag, Change: change, Undo: []changelog.Step{{Photos: []string{}, Change: step}},
	})
}

// TakeBack undoes what a program has done with a tag. If somebody has changed the same
// about it since then, it returns changelog.ErrChangedSince. A new tag is hidden,
// because photos can have it by now, unless somebody has changed anything about it.
func (repository *Repository) TakeBack(ctx context.Context, actor Actor, entry changelog.Entry) error {
	back := wayBack{entry: entry}
	if err := json.Unmarshal(entry.Undo[0].Change, &back); err != nil {
		return fmt.Errorf("read how to take back a change of tags: %w", err)
	}
	_, err := repository.applyToLatest(ctx, actor, back.Library, func([]TaxonomyNode) (TaxonomyInput, bool) {
		return TaxonomyInput{Operation: taxonomyUndo, undo: &back}, true
	})
	return err
}

// undo gives tags back what a program has changed, all of it or nothing.
func (back wayBack) undo(nodes []TaxonomyNode) error {
	now := make(map[string]*TaxonomyNode, len(nodes))
	for index := range nodes {
		now[nodes[index].ID] = &nodes[index]
	}
	for _, tag := range back.Tags {
		node, before := now[tag.After.ID], tag.After
		before.Deprecated = true
		if tag.Before != nil {
			before = *tag.Before
		} else if node != nil && *node != tag.After {
			return changelog.ErrChangedSince
		}
		if node == nil || !earlier(&node.Label, before.Label, tag.After.Label) || !earlier(&node.Description, before.Description, tag.After.Description) ||
			!earlier(&node.ParentID, before.ParentID, tag.After.ParentID) || !earlier(&node.Deprecated, before.Deprecated, tag.After.Deprecated) ||
			!earlier(&node.Merged, before.Merged, tag.After.Merged) {
			return changelog.ErrChangedSince
		}
	}
	for _, tag := range back.Tags {
		if node := now[tag.After.ID]; !node.Deprecated && node.goBelow(nodes, node.ParentID) != nil {
			return changelog.ErrChangedSince // there is another one of its name by now
		}
	}
	for _, node := range nodes {
		if node.ParentID != "" && !node.Deprecated && now[node.ParentID].Deprecated {
			return changelog.ErrChangedSince
		}
	}
	if validateTree(nodes) != nil {
		return changelog.ErrChangedSince
	}
	return nil
}

// earlier gives back what was there before, unless it has been changed again.
func earlier[Value comparable](value *Value, before, after Value) bool {
	if before == after {
		return true
	}
	if *value != after {
		return false
	}
	*value = before
	return true
}
