package api

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

type tagListInput struct {
	Library string      `json:"library,omitempty" jsonschema:"ID, if there are several"`
	Changes []tagChange `json:"changes,omitempty" jsonschema:"one after the other. Without them, you see the list"`
}

type tagChange struct {
	Tag         string  `json:"tag,omitempty" jsonschema:"name or ID. Without it, a new tag"`
	Name        string  `json:"name,omitempty" jsonschema:"the new name"`
	Description *string `json:"description,omitempty" jsonschema:"what the tag is for, in one line. Models that describe photos read it"`
	Below       string  `json:"below,omitempty" jsonschema:"name or ID of the group or tag above it"`
	Hidden      *bool   `json:"hidden,omitempty" jsonschema:"Photos keep a hidden tag, but nobody is offered it. Tags below it are hidden as well"`
	MergeInto   string  `json:"merge_into,omitempty" jsonschema:"name or ID of the tag that it becomes a part of. That one then finds its photos, and has the tags below it"`
}

func changeTagList(visit *visit, input tagListInput) ([]mcp.Content, error) {
	library, err := visit.library(input.Library)
	if err != nil {
		return nil, err
	}
	address := "/api/v1/libraries/" + url.PathEscape(library) + "/taxonomy"
	var list tagList
	if err := visit.ask(http.MethodGet, address, nil, &list); err != nil {
		return nil, err
	}
	if len(input.Changes) == 0 {
		return data(map[string]any{"groups": list.below("")})
	}
	for index, change := range input.Changes {
		steps, err := change.steps(list)
		for _, step := range steps {
			step["expected_generation"] = list.Generation
			var next tagList
			if err = visit.ask(http.MethodPost, address+"/commands", step, &next); err != nil {
				break
			}
			list = next
		}
		if err != nil {
			return nil, fmt.Errorf("change %d: %w. What comes before it is done", index+1, err)
		}
	}
	return saying("This is done. undo_change takes each step back."), nil
}

// steps are what the gallery has to do for a change, one after the other.
func (change tagChange) steps(list tagList) (steps []map[string]any, err error) {
	name := norm.NFC.String(strings.TrimSpace(change.Name))
	tag, wrongTag := list.find(change.Tag)
	above, wrongAbove := list.find(change.Below)
	into, wrongInto := list.find(change.MergeInto)
	if err := cmp.Or(wrongTag, wrongAbove, wrongInto); err != nil {
		return nil, err
	}
	if tag.ID == "" {
		if name == "" || above.ID == "" {
			return nil, errors.New(`a new tag needs a "name", and "below" for the group or tag above it`)
		}
		if into.ID != "" || change.Hidden != nil && *change.Hidden {
			return nil, errors.New("a new tag cannot be hidden or a part of another one from the start. Make it first, and change it after that")
		}
		step := map[string]any{"operation": tags.TaxonomyCreate, "parent_node_id": above.ID, "label": name}
		if change.Description != nil {
			step["description"] = *change.Description
		}
		return []map[string]any{step}, nil
	}
	add := func(operation tags.TaxonomyOperation, more map[string]any) {
		more["operation"], more["node_id"] = operation, tag.ID
		steps = append(steps, more)
	}
	// What is a part of another tag has to be its own first, and a tag below a hidden one
	// has to move away before it is seen again.
	show := change.Hidden != nil && !*change.Hidden
	if show && tag.Merged {
		add(tags.TaxonomyReactivate, map[string]any{})
	}
	if above.ID != "" {
		add(tags.TaxonomyMove, map[string]any{"parent_node_id": above.ID})
	}
	if show && !tag.Merged {
		add(tags.TaxonomyReactivate, map[string]any{})
	}
	if name != "" {
		add(tags.TaxonomyRename, map[string]any{"label": name})
	}
	if change.Description != nil {
		add(tags.TaxonomyDescribe, map[string]any{"description": *change.Description})
	}
	if change.Hidden != nil && *change.Hidden {
		add(tags.TaxonomyDeprecate, map[string]any{})
	}
	if into.ID != "" {
		add(tags.TaxonomyMerge, map[string]any{"into_node_id": into.ID})
	}
	if len(steps) == 0 {
		return nil, errors.New("say what is to change")
	}
	return steps, nil
}

type tagList struct {
	Generation int64
	Nodes      []tags.TaxonomyNode
}

type shownTag struct {
	Name string `json:"name"`
	// ID is only there if another tag has the same name.
	ID          string     `json:"id,omitempty"`
	Description string     `json:"description,omitempty"`
	Hidden      bool       `json:"hidden,omitempty"`
	Merged      bool       `json:"merged,omitempty"`
	Tags        []shownTag `json:"tags,omitempty"`
}

func (list tagList) below(id string) (shown []shownTag) {
	for _, node := range list.Nodes {
		if node.ParentID != id {
			continue
		}
		tag := shownTag{Name: node.Label, Description: node.Description, Hidden: node.Deprecated && !node.Merged, Merged: node.Merged, Tags: list.below(node.ID)}
		if len(list.named(node.Label)) > 1 {
			tag.ID = node.ID
		}
		shown = append(shown, tag)
	}
	return shown
}

func (list tagList) named(name string) (found []tags.TaxonomyNode) {
	for _, node := range list.Nodes {
		if strings.EqualFold(node.Label, name) {
			found = append(found, node)
		}
	}
	return found
}

// find returns the tag with a name or an ID, or nothing for an empty one. Of several with
// the same name, it takes the only one that is not hidden.
func (list tagList) find(name string) (tags.TaxonomyNode, error) {
	if name = norm.NFC.String(strings.TrimSpace(name)); name == "" {
		return tags.TaxonomyNode{}, nil
	}
	if index := slices.IndexFunc(list.Nodes, func(node tags.TaxonomyNode) bool { return node.ID == name }); index >= 0 {
		return list.Nodes[index], nil
	}
	found := list.named(name)
	if seen := slices.DeleteFunc(slices.Clone(found), func(node tags.TaxonomyNode) bool { return node.Deprecated }); len(seen) > 0 {
		found = seen
	}
	switch len(found) {
	case 0:
		return tags.TaxonomyNode{}, fmt.Errorf("there is no tag %q", name)
	case 1:
		return found[0], nil
	}
	return tags.TaxonomyNode{}, fmt.Errorf("there are %d tags with the name %q. Their IDs are in the list", len(found), name)
}

// library returns the one that a program has named, or the only one of its person.
func (visit *visit) library(given string) (string, error) {
	if given != "" {
		return given, nil
	}
	memberships, err := visit.dependencies.Identity.ListMemberships(visit.request.Context(), visit.session().User.ID)
	if err != nil {
		return "", err
	}
	if len(memberships) == 1 {
		return memberships[0].LibraryID, nil
	}
	names := "say in which library, with its ID."
	for _, membership := range memberships {
		names += fmt.Sprintf(" %q is %s.", membership.LibraryName, membership.LibraryID)
	}
	return "", errors.New(names)
}
