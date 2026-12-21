package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type createCategoryInput struct {
	Name        string `json:"name"`
	ParentUID   string `json:"parent_uid,omitempty" jsonschema:"Existing parent category UID; omit for a root category"`
	CookbookUID string `json:"cookbook_uid,omitempty"`
}

type renameCategoryInput struct {
	UID  string `json:"uid" jsonschema:"Existing category UID from list_categories"`
	Name string `json:"name" jsonschema:"New category name"`
}

func (s *snapshot) bookID(uid string) string {
	if uid != "" {
		return uid
	}
	for _, b := range s.cookbooks {
		if b["is_default"] == true {
			return b.str("uid")
		}
	}
	return ""
}

func (s *snapshot) siblings(parent, book string) []record {
	return selectRows(s.categories, func(c record) bool {
		return c.str("parent_uid") == parent && s.bookID(c.str("cookbook_uid")) == s.bookID(book)
	})
}

func editableCategory(r record) bool {
	return r != nil && r["is_builtin"] != true && r["built_in"] != true && r["is_builtin_category"] != true
}

// An empty uid is reserved for creation. The rename tool validates its
// required UID before entering this shared path.
func (l *library) saveCategory(ctx context.Context, uid, name, parent, book string) (record, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("category name cannot be blank")
	}
	l.writer.Lock()
	defer l.writer.Unlock()
	s, err := l.load()
	if err != nil {
		return nil, err
	}
	var categories []record
	if err := l.cloud.get(ctx, "categories", &categories); err != nil {
		return nil, err
	}
	var changed record
	if uid != "" {
		changed = maps.Clone(byID(categories, uid))
		if !editableCategory(changed) {
			return nil, errors.New("category UID not found")
		}
	} else {
		uid = newUID()
		changed = record{"uid": uid, "parent_uid": nil, "cookbook_uid": nil}
		if book != "" {
			b := byID(s.cookbooks, book)
			if b == nil {
				return nil, errors.New("cookbook UID not found")
			}
			if b["is_default"] != true {
				changed["cookbook_uid"] = book
			}
		}
		if parent != "" {
			p := byID(categories, parent)
			if !editableCategory(p) || book != "" && s.bookID(p.str("cookbook_uid")) != book {
				return nil, errors.New("parent category not found in this cookbook")
			}
			changed["parent_uid"], changed["cookbook_uid"] = parent, p["cookbook_uid"]
		}
		fresh := *s
		fresh.categories = categories
		changed["order_flag"] = nextOrder(fresh.siblings(parent, changed.str("cookbook_uid")))
	}
	changed["name"] = name
	return l.commitChanges(ctx, s, batch("categories", []record{changed}, record{"category": changed, "uid": uid, "name": name}, false))
}

type categoryList struct {
	Cookbook     string `json:"cookbook,omitempty" jsonschema:"Cookbook name or UID"`
	Hierarchical bool   `json:"hierarchical,omitempty"`
	Counts       bool   `json:"counts,omitempty" jsonschema:"Include direct active recipe counts"`
}
type moveCategoryInput struct {
	UID       string `json:"uid"`
	ParentUID string `json:"parent_uid" jsonschema:"New parent UID or empty string for root"`
}
type categoryOrder struct {
	ParentUID   string `json:"parent_uid,omitempty"`
	CookbookUID string `json:"cookbook_uid,omitempty"`
	ordering
}
type deleteInput struct {
	UID     string `json:"uid"`
	Preview bool   `json:"preview,omitempty"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"Required for a populated category or menu"`
}
type assignment struct {
	ID     string   `json:"id"`
	Add    []string `json:"add,omitempty" jsonschema:"Category UIDs to add"`
	Remove []string `json:"remove,omitempty" jsonschema:"Category UIDs to remove"`
}

func (s *snapshot) categoryCounts() map[string]int {
	counts := map[string]int{}
	for _, e := range s.index {
		for _, c := range e.categories {
			counts[c.id]++
		}
	}
	return counts
}

func (s *snapshot) listCategories(in categoryList) record {
	counts := s.categoryCounts()
	out := []record{}
	group := map[string][]record{}
	for _, c := range sortedRows(s.categories) {
		bid := s.bookID(c.str("cookbook_uid"))
		if in.Cookbook != "" && !strings.EqualFold(bid, in.Cookbook) && !strings.EqualFold(byID(s.cookbooks, bid).str("name"), in.Cookbook) {
			continue
		}
		row := maps.Clone(c)
		if in.Counts {
			row["recipe_count"] = counts[row.str("uid")]
		}
		out = append(out, row)
		if in.Hierarchical {
			k := c.str("parent_uid")
			if byID(s.categories, k) == nil {
				k = ""
			}
			group[k] = append(group[k], row)
		}
	}
	if in.Hierarchical {
		for _, c := range out {
			children := group[c.str("uid")]
			if children == nil {
				children = []record{}
			}
			c["children"] = children
		}
		out = group[""]
		if out == nil {
			out = []record{}
		}
	}
	return record{"categories": out}
}

func (s *snapshot) moveCategory(in moveCategoryInput) (changes, error) {
	r := maps.Clone(byID(s.categories, in.UID))
	if !editableCategory(r) {
		return changes{}, errors.New("unknown or protected category")
	}
	seen := map[string]bool{in.UID: true}
	for id := in.ParentUID; id != ""; {
		parent := byID(s.categories, id)
		if seen[id] || !editableCategory(parent) || s.bookID(parent.str("cookbook_uid")) != s.bookID(r.str("cookbook_uid")) {
			return changes{}, errors.New("missing parent, cycle or cross-cookbook move")
		}
		seen[id] = true
		id = parent.str("parent_uid")
	}
	if in.ParentUID == r.str("parent_uid") {
		return changes{}, errors.New("already under this parent")
	}
	r["parent_uid"] = nil
	if in.ParentUID != "" {
		r["parent_uid"] = in.ParentUID
	}
	r["order_flag"] = nextOrder(s.siblings(in.ParentUID, r.str("cookbook_uid")))
	return single("categories", r), nil
}

func (s *snapshot) deleteCategory(in deleteInput) (changes, error) {
	c := byID(s.categories, in.UID)
	if !editableCategory(c) {
		return changes{}, errors.New("unknown or protected category")
	}
	affected := []string{}
	for _, e := range s.byRecipe {
		if matchesLabelID(e.categories, in.UID) {
			affected = append(affected, e.id)
		}
	}
	slices.Sort(affected)
	order := nextOrder(s.siblings("", c.str("cookbook_uid")))
	children := []string{}
	rows := []record{}
	for _, child := range sortedRows(s.categories) {
		if child.str("parent_uid") != in.UID {
			continue
		}
		if !editableCategory(child) {
			return changes{}, errors.New("protected child category")
		}
		r := maps.Clone(child)
		r["parent_uid"], r["order_flag"] = nil, order
		order++
		children = append(children, r.str("uid"))
		rows = append(rows, r)
	}
	if !in.Preview && !in.Confirm && len(children)+len(affected) > 0 {
		return changes{}, errors.New("populated category; preview first and set confirm=true to remove only the category")
	}
	return batch("categories", append(rows, tombstone(c)), record{"uid": in.UID, "recipe_uids": affected, "children_to_root": children}, in.Preview), nil
}

func matchesLabelID(labels []label, uid string) bool {
	return slices.ContainsFunc(labels, func(l label) bool { return l.id == uid })
}

func (s *snapshot) assigned(r record, in assignment) ([]string, error) {
	ids := []string{}
	prev, _ := r["categories"].([]any)
	for _, v := range prev {
		if id, ok := v.(string); ok && byID(s.categories, id) != nil {
			ids = append(ids, id)
		}
	}
	seen := map[string]bool{}
	for _, id := range slices.Concat(in.Add, in.Remove) {
		c := byID(s.categories, id)
		if !editableCategory(c) || seen[id] {
			return nil, errors.New("unknown, duplicate or conflicting category UID")
		}
		seen[id] = true
	}
	for _, id := range in.Remove {
		ids = slices.DeleteFunc(ids, func(v string) bool { return v == id })
	}
	for _, id := range in.Add {
		book := s.bookID(byID(s.categories, id).str("cookbook_uid"))
		if e := s.byRecipe[in.ID]; e != nil && len(e.books) > 0 && !matchesLabelID(e.books, book) {
			return nil, errors.New("category belongs to another cookbook")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(seen) == 0 {
		return nil, errors.New("specify category UIDs to add or remove")
	}
	return ids, nil
}

func categoryTools(server *mcp.Server, l *library) {
	tool(server, l, "list_categories", "List categories, optionally as a tree with direct active recipe counts.", true, func(_ context.Context, s *snapshot, in categoryList) (record, error) {
		return s.listCategories(in), nil
	})
	tool(server, l, "get_category", "Get a category, parent, immediate children and direct active recipe count.", true, func(_ context.Context, s *snapshot, in uidInput) (record, error) {
		r := byID(s.categories, in.UID)
		if r == nil {
			return nil, errors.New("category not found")
		}
		return record{"category": r, "parent": byID(s.categories, r.str("parent_uid")), "children": sortedRows(s.siblings(in.UID, r.str("cookbook_uid"))), "recipe_count": s.categoryCounts()[in.UID]}, nil
	})
	editTool(server, l, "move_category", "Move a category within its cookbook. Use an empty parent_uid for root.", (*snapshot).moveCategory)
	editTool(server, l, "delete_category", "Remove one category, moving children to root and preserving recipes. Preview reports affected IDs; populated categories require confirm.", (*snapshot).deleteCategory)
	editTool(server, l, "reorder_categories", "Set custom order of all siblings. Omit parent_uid for root.", func(s *snapshot, in categoryOrder) (changes, error) {
		book := in.CookbookUID
		if in.ParentUID != "" {
			p := byID(s.categories, in.ParentUID)
			if p == nil || book != "" && book != s.bookID(p.str("cookbook_uid")) {
				return changes{}, errors.New("invalid parent or cookbook")
			}
			book = p.str("cookbook_uid")
		}
		return reorder("categories", s.siblings(in.ParentUID, book), in.ordering)
	})
	tool(server, l, "categorize_recipe", "Add or remove category UIDs on one active recipe, preserving other assignments.", false, func(ctx context.Context, _ *snapshot, in assignment) (record, error) {
		return l.write(ctx, recipeEdit{action: updateRecipe, id: in.ID, assignment: &in})
	})
}
