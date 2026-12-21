package main

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Use UTC as a civil-date carrier. Only "today" and timed exports need
// a real location. Paprika's midnight string contains no offset.
func parseDay(d string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, d)
	if err != nil || t.Year() < 1 {
		return time.Time{}, errors.New("expected a valid YYYY-MM-DD date")
	}
	return t, nil
}

func day(t time.Time) string { return t.Format(time.DateOnly) }

func mealDate(r record) string {
	d, _, _ := strings.Cut(r.str("date"), " ")
	return d
}

type dateRange struct {
	Start string `json:"start_date" jsonschema:"Inclusive YYYY-MM-DD"`
	End   string `json:"end_date" jsonschema:"Inclusive YYYY-MM-DD"`
}

func (r dateRange) bounds() (time.Time, time.Time, error) {
	start, err := parseDay(r.Start)
	if err != nil {
		return start, time.Time{}, err
	}
	end, err := parseDay(r.End)
	if err == nil && end.Before(start) {
		err = errors.New("end_date precedes start_date")
	}
	return start, end, err
}

type planView struct {
	Date     string `json:"date,omitempty" jsonschema:"YYYY-MM-DD anchor; defaults to today in server TIMEZONE"`
	View     string `json:"view,omitempty" jsonschema:"day (default), week or month; alternatively supply start_date and end_date"`
	Start    string `json:"start_date,omitempty"`
	End      string `json:"end_date,omitempty"`
	MealType string `json:"meal_type,omitempty"`
}

func (l *library) location() *time.Location {
	if l.zone == nil {
		return time.UTC
	}
	return l.zone
}

func (l *library) period(in planView) (dateRange, error) {
	if in.Start != "" || in.End != "" {
		if in.View != "" || in.Date != "" {
			return dateRange{}, errors.New("use either a date and view or an explicit range")
		}
		r := dateRange{in.Start, in.End}
		_, _, err := r.bounds()
		return r, err
	}
	d, err := parseDay(cmp.Or(in.Date, day(time.Now().In(l.location()))))
	if err != nil {
		return dateRange{}, err
	}
	end := d
	switch in.View {
	case "", "day":
	case "week":
		d = d.AddDate(0, 0, -(int(d.Weekday()-l.weekStart)+7)%7)
		end = d.AddDate(0, 0, 6)
	case "month":
		d = d.AddDate(0, 0, 1-d.Day())
		end = d.AddDate(0, 1, -1)
	default:
		return dateRange{}, errors.New("view must be day, week or month")
	}
	return dateRange{day(d), day(end)}, nil
}

func (s *snapshot) resolveType(value string) (record, error) {
	if t := byID(s.MealTypes, value); t != nil {
		return t, nil
	}
	var found record
	for _, t := range s.MealTypes {
		if t["deleted"] != true && strings.EqualFold(t.str("name"), strings.TrimSpace(value)) {
			if found != nil {
				return nil, errors.New("ambiguous meal type; use UID")
			}
			found = t
		}
	}
	if found == nil {
		return nil, errors.New("unknown meal type; use list_meal_types")
	}
	return found, nil
}

func (s *snapshot) typeFor(r record) record {
	if uid := r.str("type_uid"); uid != "" {
		return byID(s.MealTypes, uid)
	}
	if r["type"] != nil {
		for _, t := range s.MealTypes {
			if t["deleted"] != true && !customType(t) && numericValue(t["original_type"]) == numericValue(r["type"]) {
				return t
			}
		}
	}
	return nil
}

func (s *snapshot) mealOrder(a, b record) int {
	if c := cmp.Compare(a.str("date"), b.str("date")); c != 0 {
		return c
	}
	return cmp.Or(cmp.Compare(numericValue(a["day"]), numericValue(b["day"])), order(s.typeFor(a), s.typeFor(b)), order(a, b))
}

func kind(r record) string {
	if r.str("recipe_uid") != "" {
		return "recipe"
	}
	if r["is_ingredient"] == true {
		return "ingredient"
	}
	return "note"
}

func (s *snapshot) describe(r record) record {
	out := maps.Clone(r)
	if r["date"] != nil {
		out["date"] = mealDate(r)
	}
	out["kind"] = kind(r)
	out["meal_type"] = s.typeFor(r)["name"]
	if rec := s.recipes[r.str("recipe_uid")]; rec != nil {
		out["recipe_name"] = rec["name"]
	}
	return out
}

type paging struct {
	Limit  int `json:"limit,omitempty" jsonschema:"1–100, default 25"`
	Offset int `json:"offset,omitempty"`
}

func (p paging) page(key string, rows []record) (record, error) {
	if p.Limit == 0 {
		p.Limit = 25
	}
	if p.Limit < 1 || p.Limit > 100 || p.Offset < 0 {
		return nil, errors.New("limit must be 1–100 and offset nonnegative")
	}
	start := min(p.Offset, len(rows))
	end := min(start+p.Limit, len(rows))
	out := record{key: rows[start:end], "total": len(rows), "offset": p.Offset}
	if end < len(rows) {
		out["next_offset"] = end
	}
	return out, nil
}

type mealFilter struct {
	Start      string `json:"start_date,omitempty" jsonschema:"Inclusive YYYY-MM-DD"`
	End        string `json:"end_date,omitempty" jsonschema:"Inclusive YYYY-MM-DD"`
	Query      string `json:"query,omitempty" jsonschema:"Substring of entry text or current linked recipe name"`
	RecipeUID  string `json:"recipe_uid,omitempty"`
	RecipeName string `json:"recipe_name,omitempty"`
	MealType   string `json:"meal_type,omitempty" jsonschema:"Exact meal type name or UID"`
	Category   string `json:"category,omitempty"`
	Cookbook   string `json:"cookbook,omitempty"`
	Kind       string `json:"kind,omitempty" jsonschema:"recipe, note or ingredient"`
}

type mealSearch struct {
	mealFilter
	Sort string `json:"sort,omitempty" jsonschema:"asc (default) or desc by date"`
	paging
}

func (s *snapshot) matchMeals(f mealFilter) ([]record, error) {
	for _, d := range []string{f.Start, f.End} {
		if d != "" {
			if _, err := parseDay(d); err != nil {
				return nil, err
			}
		}
	}
	if f.End != "" && f.Start > f.End {
		return nil, errors.New("end_date precedes start_date")
	}
	switch f.Kind {
	case "", "recipe", "ingredient", "note":
	default:
		return nil, errors.New("kind must be recipe, note or ingredient")
	}
	var typeID string
	if f.MealType != "" {
		t, err := s.resolveType(f.MealType)
		if err != nil {
			return nil, err
		}
		typeID = t.str("uid")
	}
	q, name := strings.ToLower(f.Query), strings.ToLower(f.RecipeName)
	return selectRows(s.schedule, func(r record) bool {
		d, id := mealDate(r), r.str("recipe_uid")
		if d < f.Start || f.End != "" && d > f.End || f.Kind != "" && kind(r) != f.Kind || f.RecipeUID != "" && id != f.RecipeUID ||
			typeID != "" && s.typeFor(r).str("uid") != typeID {
			return false
		}
		if f.Category != "" || f.Cookbook != "" {
			e := s.byRecipe[id]
			if e == nil || !matchesLabel(e.categories, f.Category) || !matchesLabel(e.books, f.Cookbook) {
				return false
			}
		}
		current, stored := strings.ToLower(s.recipes[id].str("name")), strings.ToLower(r.str("name"))
		matches := func(term string) bool { return strings.Contains(current, term) || strings.Contains(stored, term) }
		return matches(q) && (name == "" || id != "" && matches(name))
	}), nil
}

func (l *library) plan(_ context.Context, s *snapshot, in planView) (record, error) {
	r, err := l.period(in)
	if err != nil {
		return nil, err
	}
	rows, err := s.matchMeals(mealFilter{Start: r.Start, End: r.End, MealType: in.MealType})
	if err != nil {
		return nil, err
	}
	for i, m := range rows {
		rows[i] = s.describe(m)
	}
	return record{"start_date": r.Start, "end_date": r.End, "meals": rows, "total": len(rows)}, nil
}

type historyInput struct {
	mealFilter
	IncludeUnscheduled bool   `json:"include_unscheduled,omitempty" jsonschema:"Include matching active recipes with zero occurrences in this interval"`
	Sort               string `json:"sort,omitempty" jsonschema:"frequency (default), recent or least"`
	paging
}

func history(_ context.Context, s *snapshot, in historyInput) (record, error) {
	if in.Kind != "" && in.Kind != "recipe" {
		return nil, errors.New("history summarizes recipe meals only")
	}
	in.Kind = "recipe"
	if in.End == "" {
		return nil, errors.New("supply end_date for the last day of history")
	}
	rows, err := s.matchMeals(in.mealFilter)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	last, names := map[string]string{}, map[string]string{}
	for _, m := range rows {
		id := m.str("recipe_uid")
		counts[id]++
		last[id], names[id] = mealDate(m), cmp.Or(s.recipes[id].str("name"), m.str("name"))
	}
	if in.IncludeUnscheduled {
		for _, e := range s.index {
			if in.RecipeUID != "" && e.id != in.RecipeUID || !matchesLabel(e.categories, in.Category) || !matchesLabel(e.books, in.Cookbook) ||
				!strings.Contains(e.text[0], strings.ToLower(in.Query)) || !strings.Contains(e.text[0], strings.ToLower(in.RecipeName)) {
				continue
			}
			names[e.id] = s.recipes[e.id].str("name")
		}
	}
	out := []record{}
	for id, name := range names {
		out = append(out, record{"recipe_uid": id, "name": name, "count": counts[id], "last_date": last[id]})
	}
	switch in.Sort {
	case "", "frequency", "recent", "least":
	default:
		return nil, errors.New("sort must be frequency, recent or least")
	}
	slices.SortFunc(out, func(a, b record) int {
		x, y := a.str("recipe_uid"), b.str("recipe_uid")
		c := cmp.Compare(counts[y], counts[x])
		if in.Sort == "recent" {
			c = cmp.Compare(last[y], last[x])
		}
		if in.Sort == "least" {
			c = -c
		}
		return cmp.Or(c, cmp.Compare(names[x], names[y]), cmp.Compare(x, y))
	})
	return in.page("recipes", out)
}

func plannerTools(server *mcp.Server, l *library) {
	tool(server, l, "get_meal_plan", "Show a day, week, month or inclusive date range in planner order.", true, l.plan)
	tool(server, l, "get_meal", "Get a scheduled entry by UID with its linked recipe when available.", true, func(_ context.Context, s *snapshot, in uidInput) (record, error) {
		m := byID(s.Meals, in.UID)
		if m == nil {
			return nil, errors.New("meal not found")
		}
		out := s.describe(m)
		if r := s.recipes[m.str("recipe_uid")]; r != nil {
			out["recipe"] = publicRecipe(r)
		}
		return out, nil
	})
	tool(server, l, "search_meals", "Search historical or future scheduled meals. Combine filters with AND.", true, func(_ context.Context, s *snapshot, in mealSearch) (record, error) {
		rows, err := s.matchMeals(in.mealFilter)
		if err != nil {
			return nil, err
		}
		switch in.Sort {
		case "", "asc":
		case "desc":
			slices.SortStableFunc(rows, func(a, b record) int { return cmp.Compare(b.str("date"), a.str("date")) })
		default:
			return nil, errors.New("sort must be asc or desc")
		}
		for i, m := range rows {
			rows[i] = s.describe(m)
		}
		return in.page("meals", rows)
	})
	tool(server, l, "get_meal_history", "Count scheduled recipe occurrences and last dates, with optional unscheduled recipes.", true, func(ctx context.Context, s *snapshot, in historyInput) (record, error) {
		if in.End == "" {
			in.End = day(time.Now().In(l.location()))
		}
		return history(ctx, s, in)
	})
	tool(server, l, "export_meal_plan", "Export the selected plan as Markdown or iCalendar text.", true, l.export)
	mealTools(server, l)
	mealTypeTools(server, l)
	menuTools(server, l)
}
