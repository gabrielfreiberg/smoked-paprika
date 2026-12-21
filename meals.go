package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The MCP schema accepts either numeric multipliers or fraction/percent text.
type scaleValue interface{}

type itemContent struct {
	RecipeUID  string     `json:"recipe_uid,omitempty" jsonschema:"Supply exactly one of recipe_uid, note or ingredient"`
	Note       string     `json:"note,omitempty"`
	Ingredient string     `json:"ingredient,omitempty"`
	Scale      scaleValue `json:"scale,omitempty" jsonschema:"Recipe multiplier: number, fraction like 1/2 or percentage like 50%. Use 1 to reset"`
}

type newMeal struct {
	Date     string `json:"date" jsonschema:"YYYY-MM-DD"`
	MealType string `json:"meal_type" jsonschema:"Meal type name or UID"`
	itemContent
}

type entryEdits struct {
	MealType string     `json:"meal_type,omitempty"`
	Text     *string    `json:"text,omitempty" jsonschema:"New text for a note or ingredient"`
	Scale    scaleValue `json:"scale,omitempty" jsonschema:"Recipe multiplier, fraction or percentage. Use 1 to reset"`
	Order    *int       `json:"order_flag,omitempty" jsonschema:"Zero-based display order; use reorder for an exact permutation"`
}

type mealUpdate struct {
	UID  string `json:"uid"`
	Date string `json:"date,omitempty"`
	entryEdits
}

type reschedule struct {
	UID      string `json:"uid"`
	Date     string `json:"date" jsonschema:"Target YYYY-MM-DD"`
	MealType string `json:"meal_type,omitempty"`
}

type mealOrdering struct {
	Date     string `json:"date"`
	MealType string `json:"meal_type"`
	ordering
}

type planBatch struct {
	Meals   []newMeal `json:"meals"`
	Preview bool      `json:"preview,omitempty" jsonschema:"Validate and show changes without saving"`
}

type copyPlan struct {
	dateRange
	Target   string `json:"target_start_date"`
	MealType string `json:"meal_type,omitempty"`
	Preview  bool   `json:"preview,omitempty"`
}

type clearPlan struct {
	dateRange
	MealType     string `json:"meal_type,omitempty"`
	Preview      bool   `json:"preview,omitempty"`
	Confirmation string `json:"confirmation,omitempty" jsonschema:"Pass the token returned by the preview after checking the affected meals"`
}

var scalePattern = regexp.MustCompile(`^(?:[0-9]+(?:\.[0-9]+)?|[0-9]+/[0-9]+)%?$`)

func setScale(r record, value any) error {
	if value == nil {
		return nil
	}
	if kind(r) != "recipe" {
		return errors.New("only recipe entries can be scaled")
	}
	text := strings.TrimSpace(fmt.Sprint(value))
	if len(text) > 32 || !scalePattern.MatchString(text) {
		return errors.New("use a positive numeric scale, fraction or percentage")
	}
	ratio, ok := new(big.Rat).SetString(strings.TrimSuffix(text, "%"))
	if !ok || ratio.Sign() <= 0 {
		return errors.New("invalid scale")
	}
	if strings.HasSuffix(text, "%") {
		ratio.Quo(ratio, big.NewRat(100, 1))
	}
	if ratio.Num().BitLen() > 31 || ratio.Denom().BitLen() > 31 {
		return errors.New("scale out of range")
	}
	r["scale"] = nil
	if ratio.Cmp(big.NewRat(1, 1)) != 0 {
		r["scale"] = ratio.String()
	}
	return nil
}

func (s *snapshot) content(in itemContent) (record, error) {
	n := 0
	for _, v := range []string{in.RecipeUID, in.Note, in.Ingredient} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		return nil, errors.New("supply exactly one of recipe_uid, note or ingredient")
	}
	r := record{"uid": newUID(), "name": in.Note, "recipe_uid": nil, "is_ingredient": false, "scale": nil}
	if in.RecipeUID != "" {
		recipe := s.recipes[in.RecipeUID]
		if recipe == nil || recipe["in_trash"] == true || recipe["deleted"] == true {
			return nil, errors.New("active recipe not found")
		}
		r["recipe_uid"], r["name"] = in.RecipeUID, recipe.str("name")
	} else if in.Ingredient != "" {
		r["name"], r["is_ingredient"] = in.Ingredient, true
	}
	if strings.TrimSpace(r.str("name")) == "" {
		return nil, errors.New("entry text cannot be blank")
	}
	return r, setScale(r, in.Scale)
}

func (s *snapshot) editEntry(r record, in entryEdits, meal bool) error {
	if in.Text != nil {
		if kind(r) == "recipe" || strings.TrimSpace(*in.Text) == "" {
			return errors.New("text requires a nonblank note or ingredient")
		}
		r["name"] = *in.Text
	}
	if in.Order != nil {
		if *in.Order < 0 || *in.Order > 1<<31-1 {
			return errors.New("invalid order_flag")
		}
		r["order_flag"] = *in.Order
	}
	if in.MealType != "" {
		t, err := s.resolveType(in.MealType)
		if err != nil {
			return err
		}
		r["type_uid"] = t["uid"]
		if meal {
			r["type"] = t["original_type"]
			if r["type"] == nil {
				r["type"] = 3
			}
		}
	}
	return setScale(r, in.Scale)
}

func (s *snapshot) makeMeal(in newMeal) (record, error) {
	if _, err := parseDay(in.Date); err != nil {
		return nil, err
	}
	r, err := s.content(in.itemContent)
	if err != nil {
		return nil, err
	}
	if in.MealType == "" {
		return nil, errors.New("meal_type is required")
	}
	r["date"] = in.Date + " 00:00:00"
	return r, s.editEntry(r, entryEdits{MealType: in.MealType}, true)
}

func (s *snapshot) slot(r record) string {
	return mealDate(r) + ":" + s.typeFor(r).str("uid")
}

// Append in input order within each date/type. Other entries never need a
// write, even when a destination already has one or more meals.
func (s *snapshot) appendMeals(rows []record, preview bool) (changes, error) {
	if len(rows) == 0 || len(rows) > 500 {
		return changes{}, errors.New("expected 1–500 meals")
	}
	next := map[string]int{}
	existing := map[string][]string{}
	for _, r := range s.schedule {
		k := s.slot(r)
		next[k] = max(next[k], numericValue(r["order_flag"])+1)
		existing[k] = append(existing[k], r.str("uid"))
	}
	out := []record{}
	conflicts := []record{}
	for _, r := range rows {
		if _, err := parseDay(mealDate(r)); err != nil {
			return changes{}, err
		}
		if s.typeFor(r) == nil {
			return changes{}, errors.New("meal type no longer exists")
		}
		if id := r.str("recipe_uid"); id != "" {
			rec := s.recipes[id]
			if rec == nil || rec["deleted"] == true || rec["in_trash"] == true {
				return changes{}, errors.New("cannot schedule missing or trashed recipe")
			}
		}
		k := s.slot(r)
		r["order_flag"] = next[k]
		next[k]++
		if len(existing[k]) != 0 {
			conflicts = append(conflicts, record{"date": mealDate(r), "type_uid": r["type_uid"], "existing_uids": existing[k]})
		}
		out = append(out, s.describe(r))
	}
	result := record{"meals": out, "count": len(rows), "conflicts": conflicts}
	if len(rows) == 1 {
		result["uid"] = rows[0]["uid"]
	}
	return batch("meals", rows, result, preview), nil
}

func (s *snapshot) updateMeal(in mealUpdate, copying bool) (changes, error) {
	old := byID(s.Meals, in.UID)
	if old == nil {
		return changes{}, errors.New("meal not found")
	}
	if in.Date == "" && in.entryEdits == (entryEdits{}) {
		return changes{}, errors.New("supply at least one meal change")
	}
	r := maps.Clone(old)
	if in.Date != "" {
		if _, err := parseDay(in.Date); err != nil {
			return changes{}, err
		}
		r["date"] = in.Date + " 00:00:00"
	}
	if err := s.editEntry(r, in.entryEdits, true); err != nil {
		return changes{}, err
	}
	if copying {
		r["uid"] = newUID()
	}
	if copying || s.slot(r) != s.slot(old) && in.Order == nil {
		return s.appendMeals([]record{r}, false)
	}
	return single("meals", r), nil
}

func (s *snapshot) rangeMeals(d dateRange, mealType string) ([]record, error) {
	if _, _, err := d.bounds(); err != nil {
		return nil, err
	}
	return s.matchMeals(mealFilter{Start: d.Start, End: d.End, MealType: mealType})
}

func (s *snapshot) copyPlan(in copyPlan) (changes, error) {
	target, err := parseDay(in.Target)
	if err != nil {
		return changes{}, err
	}
	rows, err := s.rangeMeals(in.dateRange, in.MealType)
	if err != nil {
		return changes{}, err
	}
	start, _ := parseDay(in.Start)
	for i, r := range rows {
		d, err := parseDay(mealDate(r))
		if err != nil {
			return changes{}, err
		}
		rows[i] = maps.Clone(r)
		rows[i]["uid"] = newUID()
		rows[i]["date"] = day(target.AddDate(0, 0, daysBetween(start, d))) + " 00:00:00"
	}
	return s.appendMeals(rows, in.Preview)
}

func daysBetween(a, b time.Time) int { return int((b.Unix() - a.Unix()) / 86400) }

func (s *snapshot) clearPlan(in clearPlan) (changes, error) {
	rows, err := s.rangeMeals(in.dateRange, in.MealType)
	if err != nil {
		return changes{}, err
	}
	if len(rows) > 500 {
		return changes{}, errors.New("narrow the range to at most 500 meals")
	}
	// Bind confirmation to the exact selection including contents, not a
	// boolean that might accidentally remove a newly scheduled meal.
	raw, err := json.Marshal([]any{in.Start, in.End, in.MealType, rows})
	if err != nil {
		return changes{}, err
	}
	token := fmt.Sprintf("%x", sha256.Sum256(raw))
	if !in.Preview && in.Confirmation != "" && token != in.Confirmation {
		return changes{}, errors.New("selection changed; preview again")
	}
	preview := in.Preview || in.Confirmation == ""
	result := record{"count": len(rows)}
	deletes := []record{}
	for i, r := range rows {
		deletes = append(deletes, tombstone(r))
		rows[i] = s.describe(r)
	}
	if preview {
		result["meals"], result["confirmation"] = rows, token
	}
	return batch("meals", deletes, result, preview), nil
}

func mealTools(server *mcp.Server, l *library) {
	editTool(server, l, "create_meal", "Schedule one recipe, note or ingredient on a calendar day.", func(s *snapshot, in newMeal) (changes, error) {
		r, err := s.makeMeal(in)
		if err != nil {
			return changes{}, err
		}
		return s.appendMeals([]record{r}, false)
	})
	editTool(server, l, "update_meal", "Edit date, type, order, note/ingredient text or recipe scale. Recipe and kind cannot change.", func(s *snapshot, in mealUpdate) (changes, error) { return s.updateMeal(in, false) })
	editTool(server, l, "delete_meal", "Remove one scheduled entry by UID without deleting its recipe.", func(s *snapshot, in uidInput) (changes, error) {
		r := byID(s.Meals, in.UID)
		if r == nil {
			return changes{}, errors.New("meal not found")
		}
		return single("meals", tombstone(r)), nil
	})
	for _, op := range []struct {
		name, desc string
		copy       bool
	}{
		{"move_meal", "Reschedule a meal, preserving its UID.", false},
		{"copy_meal", "Schedule a copy of a meal with a new UID.", true},
	} {
		editTool(server, l, op.name, op.desc, func(s *snapshot, in reschedule) (changes, error) {
			if _, err := parseDay(in.Date); err != nil {
				return changes{}, err
			}
			return s.updateMeal(mealUpdate{in.UID, in.Date, entryEdits{MealType: in.MealType}}, op.copy)
		})
	}
	editTool(server, l, "reorder_meals", "Reorder all entries for one day and meal type.", func(s *snapshot, in mealOrdering) (changes, error) {
		if in.MealType == "" {
			return changes{}, errors.New("specify a meal type")
		}
		rows, err := s.rangeMeals(dateRange{in.Date, in.Date}, in.MealType)
		if err != nil {
			return changes{}, err
		}
		return reorder("meals", rows, in.ordering)
	})
	editTool(server, l, "create_meal_plan", "Validate and append up to 500 meals. Preview shows occupied slots; existing meals are preserved.", func(s *snapshot, in planBatch) (changes, error) {
		if len(in.Meals) > 500 {
			return changes{}, errors.New("at most 500 meals")
		}
		rows := []record{}
		for i, m := range in.Meals {
			r, err := s.makeMeal(m)
			if err != nil {
				return changes{}, fmt.Errorf("meal %d: %w", i+1, err)
			}
			rows = append(rows, r)
		}
		return s.appendMeals(rows, in.Preview)
	})
	editTool(server, l, "copy_meal_plan", "Copy an inclusive date range to a new start, preserving spacing and appending to existing meals.", (*snapshot).copyPlan)
	editTool(server, l, "clear_meal_plan", "Preview a date range, then pass its confirmation token to remove exactly the reviewed meals.", (*snapshot).clearPlan)
}
