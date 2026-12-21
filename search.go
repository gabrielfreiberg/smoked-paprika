package main

import (
	"cmp"
	"errors"
	"slices"
	"strings"
)

type filter struct {
	Query                string   `json:"query,omitempty" jsonschema:"Text in name, ingredients, directions, notes, description or source"`
	Name                 string   `json:"name,omitempty" jsonschema:"Substring of the recipe name"`
	Ingredient           string   `json:"ingredient,omitempty" jsonschema:"Substring of the ingredients"`
	Directions           string   `json:"directions,omitempty" jsonschema:"Substring of the directions"`
	Notes                string   `json:"notes,omitempty" jsonschema:"Substring of the notes"`
	Description          string   `json:"description,omitempty" jsonschema:"Substring of the description"`
	Source               string   `json:"source,omitempty" jsonschema:"Substring of the source"`
	Category             string   `json:"category,omitempty" jsonschema:"Exact category name or UID"`
	Categories           []string `json:"categories,omitempty" jsonschema:"Category names or UIDs"`
	CategoryMatch        string   `json:"category_match,omitempty" jsonschema:"any (default) or all for categories"`
	ExcludeCategories    []string `json:"exclude_categories,omitempty"`
	IncludeSubcategories bool     `json:"include_subcategories,omitempty"`
	Uncategorized        bool     `json:"uncategorized,omitempty"`
	Cookbook             string   `json:"cookbook,omitempty" jsonschema:"Exact cookbook name or UID"`
	MinRating            int      `json:"min_rating,omitempty" jsonschema:"Minimum star rating (0–5)"`
	FavoritesOnly        bool     `json:"favorites_only,omitempty"`
	PinnedOnly           bool     `json:"pinned_only,omitempty"`
	MaxTotal             *int     `json:"max_total_minutes,omitempty" jsonschema:"Inclusive total time limit in minutes; excludes unknown times"`
	MaxCook              *int     `json:"max_cook_minutes,omitempty" jsonschema:"Inclusive cook time limit in minutes; excludes unknown times"`
	MaxPrep              *int     `json:"max_prep_minutes,omitempty" jsonschema:"Inclusive prep time limit in minutes; excludes unknown times"`
	Sort                 string   `json:"sort,omitempty" jsonschema:"name (default), rating (highest first) or recent (newest created first)"`
	Offset               int      `json:"offset,omitempty" jsonschema:"Zero-based starting offset"`
	Limit                int      `json:"limit,omitempty" jsonschema:"Maximum results (default 10, maximum 50)"`
}

type page struct {
	Category             string `json:"category,omitempty" jsonschema:"Exact category name or UID"`
	IncludeSubcategories bool   `json:"include_subcategories,omitempty"`
	Cookbook             string `json:"cookbook,omitempty" jsonschema:"Exact cookbook name or UID"`
	Offset               int    `json:"offset,omitempty" jsonschema:"Zero-based starting offset"`
	Limit                int    `json:"limit,omitempty" jsonschema:"Maximum results (default 25, maximum 100)"`
}

type label struct{ id, name string }

func matchesLabel(labels []label, value string) bool {
	if value == "" {
		return true
	}
	for _, l := range labels {
		if strings.EqualFold(l.id, value) || strings.EqualFold(l.name, value) {
			return true
		}
	}
	return false
}

type entry struct {
	id, created string
	// Field order matches the explicit text predicates in list.
	text                         [6]string
	categories, ancestors, books []label
	rating, total, cook, prep    int
	favorite, pinned             bool
}

// Build all orderings before publication. They share immutable entries but
// never reuse a previous snapshot's slice backing arrays, even after a write.
func (s *snapshot) buildIndex() {
	cats := make(map[string]record)
	for _, c := range s.categories {
		if c["deleted"] != true {
			cats[c.str("uid")] = c
		}
	}
	books := make(map[string]string)
	var defaultID string
	for _, b := range s.cookbooks {
		books[b.str("uid")] = b.str("name")
		if b["is_default"] == true {
			defaultID = b.str("uid")
		}
	}
	members := make(map[string][]label)
	for _, link := range s.membership {
		id := cmp.Or(link.str("recipe_uid"), link.str("uid"))
		book := link.str("cookbook_uid")
		if id != "" && book != "" {
			members[id] = append(members[id], label{book, books[book]})
		}
	}
	s.index, s.trash = make([]*entry, 0, len(s.recipes)), nil
	s.byRecipe = make(map[string]*entry, len(s.recipes))
	for id, r := range s.recipes {
		if r["deleted"] == true {
			continue
		}
		e := &entry{
			id: id, created: r.str("created"), books: members[id],
			rating: numericValue(r["rating"]), favorite: r["on_favorites"] == true, pinned: r["is_pinned"] == true,
			total: minutes(r, "total"), cook: minutes(r, "cook"), prep: minutes(r, "prep"),
		}
		for i, key := range [...]string{"name", "ingredients", "directions", "notes", "description", "source"} {
			e.text[i] = strings.ToLower(r.str(key))
		}
		s.byRecipe[id] = e
		ids, _ := r["categories"].([]any)
		seen := map[string]bool{}
		for _, v := range ids {
			if uid, ok := v.(string); ok && cats[uid] != nil {
				e.categories = append(e.categories, label{uid, cats[uid].str("name")})
				for c := cats[uid]; c != nil && !seen[c.str("uid")]; c = cats[c.str("parent_uid")] {
					seen[c.str("uid")] = true
					e.ancestors = append(e.ancestors, label{c.str("uid"), c.str("name")})
				}
			}
		}
		if len(e.books) == 0 {
			if book := cmp.Or(r.str("cookbook_uid"), defaultID); book != "" {
				e.books = []label{{book, books[book]}}
			}
		}
		if r["in_trash"] == true {
			s.trash = append(s.trash, e)
		} else {
			s.index = append(s.index, e)
		}
	}
	byName := func(a, b *entry) int {
		return cmp.Or(cmp.Compare(a.text[0], b.text[0]), cmp.Compare(a.id, b.id))
	}
	slices.SortFunc(s.index, byName)
	slices.SortFunc(s.trash, byName)
	s.byRating, s.recent = slices.Clone(s.index), slices.Clone(s.index)
	slices.SortStableFunc(s.byRating, func(a, b *entry) int { return cmp.Compare(b.rating, a.rating) })
	// Paprika's fixed-width YYYY-MM-DD HH:MM:SS sorts chronologically.
	slices.SortStableFunc(s.recent, func(a, b *entry) int { return cmp.Compare(b.created, a.created) })
	s.schedule = selectRows(s.Meals, nil)
	slices.SortFunc(s.schedule, s.mealOrder)
}

func (e *entry) matchesCategories(f filter) bool {
	labels := e.categories
	if f.IncludeSubcategories {
		labels = e.ancestors
	}
	if f.Uncategorized && len(labels) > 0 || !matchesLabel(labels, strings.TrimSpace(f.Category)) {
		return false
	}
	for _, name := range f.ExcludeCategories {
		if matchesLabel(labels, strings.TrimSpace(name)) {
			return false
		}
	}
	for _, name := range f.Categories {
		match := matchesLabel(labels, strings.TrimSpace(name))
		if f.CategoryMatch == "all" && !match {
			return false
		}
		if f.CategoryMatch != "all" && match {
			return true
		}
	}
	return len(f.Categories) == 0 || f.CategoryMatch == "all"
}

func (s *snapshot) list(f filter, trash bool) (record, error) {
	if f.CategoryMatch != "" && f.CategoryMatch != "any" && f.CategoryMatch != "all" {
		return nil, errors.New("category_match must be any or all")
	}
	for _, group := range [][]string{f.Categories, f.ExcludeCategories} {
		for _, v := range group {
			if strings.TrimSpace(v) == "" {
				return nil, errors.New("category filters cannot be blank")
			}
		}
	}
	if f.Offset < 0 || f.Limit < 1 || f.Limit > 100 {
		return nil, errors.New("offset must be nonnegative and limit must be 1–100")
	}
	if f.MinRating < 0 || f.MinRating > 5 {
		return nil, errors.New("min_rating must be 0–5")
	}
	for _, max := range []*int{f.MaxTotal, f.MaxCook, f.MaxPrep} {
		if max != nil && *max < 0 {
			return nil, errors.New("time limits must be nonnegative")
		}
	}
	var index []*entry
	switch f.Sort {
	case "", "name":
		index = s.index
	case "rating":
		index = s.byRating
	case "recent":
		index = s.recent
	default:
		return nil, errors.New("sort must be name, rating or recent")
	}
	if trash {
		index = s.trash
	}
	q := strings.ToLower(strings.TrimSpace(f.Query))
	terms := [...]string{f.Name, f.Ingredient, f.Directions, f.Notes, f.Description, f.Source}
	for i, term := range terms {
		terms[i] = strings.ToLower(strings.TrimSpace(term))
	}
	book := strings.TrimSpace(f.Cookbook)
	within := func(value int, max *int) bool { return max == nil || value >= 0 && value <= *max }
	results := []record{}
	total := 0
next:
	for _, e := range index {
		if f.MinRating > 0 && e.rating < f.MinRating || f.FavoritesOnly && !e.favorite || f.PinnedOnly && !e.pinned ||
			!within(e.total, f.MaxTotal) || !within(e.cook, f.MaxCook) || !within(e.prep, f.MaxPrep) ||
			!e.matchesCategories(f) || !matchesLabel(e.books, book) {
			continue
		}
		found := q == ""
		for i, term := range terms {
			if term != "" && !strings.Contains(e.text[i], term) {
				continue next
			}
			found = found || strings.Contains(e.text[i], q)
		}
		if !found {
			continue
		}
		if total >= f.Offset && len(results) < f.Limit {
			r := s.recipes[e.id]
			names := []string{}
			for _, c := range e.categories {
				if c.name != "" {
					names = append(names, c.name)
				}
			}
			results = append(results, record{"id": e.id, "name": r["name"], "categories": names, "rating": r["rating"]})
		}
		total++
	}
	out := record{"recipes": results, "total": total, "offset": f.Offset}
	if f.Offset+len(results) < total {
		out["next_offset"] = f.Offset + len(results)
	}
	return out, nil
}
