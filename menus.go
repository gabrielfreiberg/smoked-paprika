package main

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type menuList struct {
	Query string `json:"query,omitempty" jsonschema:"Substring of menu name, notes or item text"`
	paging
}

type newMenu struct {
	Name  string `json:"name"`
	Notes string `json:"notes,omitempty"`
	Days  int    `json:"days,omitempty" jsonschema:"1–366, default 1"`
}

type menuUpdate struct {
	UID   string  `json:"uid"`
	Name  *string `json:"name,omitempty"`
	Notes *string `json:"notes,omitempty"`
	Days  *int    `json:"days,omitempty"`
}

type menuCopy struct {
	UID     string  `json:"uid"`
	Name    string  `json:"name"`
	Notes   *string `json:"notes,omitempty"`
	Preview bool    `json:"preview,omitempty"`
}

type menuFromPlan struct {
	dateRange
	Name     string `json:"name"`
	Notes    string `json:"notes,omitempty"`
	MealType string `json:"meal_type,omitempty"`
	Preview  bool   `json:"preview,omitempty"`
}

type newMenuItem struct {
	MenuUID  string `json:"menu_uid"`
	Day      int    `json:"day" jsonschema:"One-based day in this menu"`
	MealType string `json:"meal_type,omitempty" jsonschema:"Optional name or UID; otherwise choose when applying the menu"`
	itemContent
}

type menuItemUpdate struct {
	UID string `json:"uid"`
	Day *int   `json:"day,omitempty"`
	entryEdits
}

type menuApply struct {
	UID      string `json:"uid"`
	Start    string `json:"start_date" jsonschema:"YYYY-MM-DD corresponding to day 1"`
	MealType string `json:"meal_type,omitempty" jsonschema:"Fallback for items without a type"`
	Preview  bool   `json:"preview,omitempty"`
}

type menuOrdering struct {
	MenuUID string `json:"menu_uid"`
	Day     int    `json:"day"`
	ordering
}

func (s *snapshot) items(id string) []record {
	items := selectRows(s.MenuItems, func(r record) bool { return r.str("menu_uid") == id })
	slices.SortFunc(items, func(a, b record) int {
		return cmp.Or(cmp.Compare(numericValue(a["day"]), numericValue(b["day"])), order(a, b))
	})
	return items
}

func listMenus(_ context.Context, s *snapshot, in menuList) (record, error) {
	rows := []record{}
	q := strings.ToLower(in.Query)
	match := func(text string) bool { return strings.Contains(strings.ToLower(text), q) }
	for _, m := range sortedRows(s.Menus) {
		items := s.items(m.str("uid"))
		if !match(m.str("name")) && !match(m.str("notes")) && !slices.ContainsFunc(items, func(i record) bool {
			return match(i.str("name")) || match(s.recipes[i.str("recipe_uid")].str("name"))
		}) {
			continue
		}
		r := maps.Clone(m)
		r["item_count"] = len(items)
		rows = append(rows, r)
	}
	return in.page("menus", rows)
}

func getMenu(_ context.Context, s *snapshot, in uidInput) (record, error) {
	m := byID(s.Menus, in.UID)
	if m == nil {
		return nil, errors.New("menu not found")
	}
	items := s.items(in.UID)
	for i, r := range items {
		items[i] = s.describe(r)
	}
	return record{"menu": m, "items": items}, nil
}

func (s *snapshot) createMenu(in newMenu, items []record, preview bool) (changes, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || in.Days < 1 || in.Days > 366 {
		return changes{}, errors.New("a menu requires a name and 1–366 days")
	}
	uid := newUID()
	m := record{"uid": uid, "name": name, "notes": in.Notes, "days": in.Days, "order_flag": nextOrder(s.Menus)}
	out := []record{}
	for _, item := range items {
		if n := numericValue(item["day"]); n < 1 || n > in.Days {
			return changes{}, errors.New("item day outside menu")
		}
		item["menu_uid"], item["uid"] = uid, newUID()
		out = append(out, s.describe(item))
	}
	return changes{[]upload{{"menus", []record{m}}, {"menuitems", items}}, record{"uid": uid, "menu": m, "items": out}, preview}, nil
}

func (s *snapshot) updateMenu(in menuUpdate) (changes, error) {
	r := maps.Clone(byID(s.Menus, in.UID))
	if r == nil {
		return changes{}, errors.New("menu not found")
	}
	if in.Name == nil && in.Notes == nil && in.Days == nil {
		return changes{}, errors.New("specify at least one menu change")
	}
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			return changes{}, errors.New("name cannot be blank")
		}
		r["name"] = strings.TrimSpace(*in.Name)
	}
	if in.Notes != nil {
		r["notes"] = *in.Notes
	}
	if in.Days != nil {
		if *in.Days < 1 || *in.Days > 366 {
			return changes{}, errors.New("days must be 1–366")
		}
		for _, item := range s.items(in.UID) {
			if numericValue(item["day"]) > *in.Days {
				return changes{}, errors.New("move or remove items beyond the new end first")
			}
		}
		r["days"] = *in.Days
	}
	return single("menus", r), nil
}

func (s *snapshot) deleteMenu(in deleteInput) (changes, error) {
	m := byID(s.Menus, in.UID)
	if m == nil {
		return changes{}, errors.New("menu not found")
	}
	items := s.items(in.UID)
	if len(items) > 0 && !in.Confirm && !in.Preview {
		return changes{}, errors.New("populated menu; preview first and pass confirm=true to remove it and its items")
	}
	ids := []string{}
	for i, r := range items {
		ids = append(ids, r.str("uid"))
		items[i] = tombstone(r)
	}
	return changes{[]upload{{"menuitems", items}, {"menus", []record{tombstone(m)}}}, record{"uid": in.UID, "item_uids": ids}, in.Preview}, nil
}

func (s *snapshot) duplicateMenu(in menuCopy) (changes, error) {
	m := byID(s.Menus, in.UID)
	if m == nil {
		return changes{}, errors.New("menu not found")
	}
	notes := m.str("notes")
	if in.Notes != nil {
		notes = *in.Notes
	}
	items := s.items(in.UID)
	for i, r := range items {
		items[i] = maps.Clone(r)
	}
	return s.createMenu(newMenu{in.Name, notes, numericValue(m["days"])}, items, in.Preview)
}

// Only copy fields shared by the meal and menu-item serializers.
func sharedFields(r record) record {
	return record{"name": r["name"], "recipe_uid": r["recipe_uid"], "is_ingredient": r["is_ingredient"], "scale": r["scale"]}
}

func (s *snapshot) savePlan(in menuFromPlan) (changes, error) {
	start, end, err := in.bounds()
	if err != nil {
		return changes{}, err
	}
	rows, err := s.rangeMeals(in.dateRange, in.MealType)
	if err != nil {
		return changes{}, err
	}
	if len(rows) == 0 {
		return changes{}, errors.New("no meals in range")
	}
	perDay := map[int]int{}
	for i, m := range rows {
		d, err := parseDay(mealDate(m))
		if err != nil {
			return changes{}, err
		}
		n := daysBetween(start, d) + 1
		r := sharedFields(m)
		r["type_uid"], r["day"], r["order_flag"] = s.typeFor(m)["uid"], n, perDay[n]
		perDay[n]++
		rows[i] = r
	}
	return s.createMenu(newMenu{in.Name, in.Notes, daysBetween(start, end) + 1}, rows, in.Preview)
}

func (s *snapshot) applyMenu(in menuApply) (changes, error) {
	m := byID(s.Menus, in.UID)
	if m == nil {
		return changes{}, errors.New("menu not found")
	}
	start, err := parseDay(in.Start)
	if err != nil {
		return changes{}, err
	}
	rows := s.items(in.UID)
	for i, r := range rows {
		n := numericValue(r["day"])
		if n < 1 || n > numericValue(m["days"]) {
			return changes{}, errors.New("item day outside menu")
		}
		meal := sharedFields(r)
		meal["uid"], meal["date"] = newUID(), day(start.AddDate(0, 0, n-1))+" 00:00:00"
		t := cmp.Or(r.str("type_uid"), in.MealType)
		if t == "" {
			return changes{}, errors.New("provide meal_type for untyped items")
		}
		if err := s.editEntry(meal, entryEdits{MealType: t}, true); err != nil {
			return changes{}, err
		}
		rows[i] = meal
	}
	return s.appendMeals(rows, in.Preview)
}

func (s *snapshot) menuDay(id string, n int) ([]record, error) {
	m := byID(s.Menus, id)
	if m == nil || n < 1 || n > numericValue(m["days"]) {
		return nil, errors.New("invalid menu or day")
	}
	return selectRows(s.MenuItems, func(item record) bool { return item.str("menu_uid") == id && numericValue(item["day"]) == n }), nil
}

func (s *snapshot) addMenuItem(in newMenuItem) (changes, error) {
	items, err := s.menuDay(in.MenuUID, in.Day)
	if err != nil {
		return changes{}, err
	}
	r, err := s.content(in.itemContent)
	if err != nil {
		return changes{}, err
	}
	r["menu_uid"], r["day"], r["type_uid"], r["order_flag"] = in.MenuUID, in.Day, nil, nextOrder(items)
	if err := s.editEntry(r, entryEdits{MealType: in.MealType}, false); err != nil {
		return changes{}, err
	}
	return single("menuitems", r), nil
}

func (s *snapshot) updateMenuItem(in menuItemUpdate) (changes, error) {
	r := maps.Clone(byID(s.MenuItems, in.UID))
	if r == nil {
		return changes{}, errors.New("menu item not found")
	}
	if in.Day == nil && in.entryEdits == (entryEdits{}) {
		return changes{}, errors.New("supply at least one item change")
	}
	if in.Day != nil && *in.Day != numericValue(r["day"]) {
		items, err := s.menuDay(r.str("menu_uid"), *in.Day)
		if err != nil {
			return changes{}, err
		}
		r["day"], r["order_flag"] = *in.Day, nextOrder(items)
	}
	if err := s.editEntry(r, in.entryEdits, false); err != nil {
		return changes{}, err
	}
	return single("menuitems", r), nil
}

func menuTools(server *mcp.Server, l *library) {
	tool(server, l, "list_menus", "List reusable menus or search by name, notes or contents.", true, listMenus)
	tool(server, l, "get_menu", "Read a reusable menu and its items in day order.", true, getMenu)
	editTool(server, l, "create_menu", "Create an empty reusable menu.", func(s *snapshot, in newMenu) (changes, error) {
		in.Days = cmp.Or(in.Days, 1)
		return s.createMenu(in, nil, false)
	})
	editTool(server, l, "update_menu", "Change a menu name, notes or number of days.", (*snapshot).updateMenu)
	editTool(server, l, "delete_menu", "Remove a menu and its items, preserving recipes and scheduled meals. Populated menus require confirm.", (*snapshot).deleteMenu)
	editTool(server, l, "duplicate_menu", "Duplicate a reusable menu with new item UIDs.", (*snapshot).duplicateMenu)
	editTool(server, l, "save_meal_plan_as_menu", "Save an inclusive date range as a reusable menu, preserving empty days.", (*snapshot).savePlan)
	editTool(server, l, "add_menu_item", "Add one recipe, note or ingredient to a menu day.", (*snapshot).addMenuItem)
	editTool(server, l, "update_menu_item", "Change item day, type, order, text or recipe scale.", (*snapshot).updateMenuItem)
	editTool(server, l, "delete_menu_item", "Remove one item by UID from a reusable menu.", func(s *snapshot, in uidInput) (changes, error) {
		r := byID(s.MenuItems, in.UID)
		if r == nil {
			return changes{}, errors.New("menu item not found")
		}
		return single("menuitems", tombstone(r)), nil
	})
	editTool(server, l, "apply_menu", "Schedule all items starting on a date, appending to existing meals. Preview shows conflicts.", (*snapshot).applyMenu)
	editTool(server, l, "reorder_menu_items", "Set the order of all items in one menu day.", func(s *snapshot, in menuOrdering) (changes, error) {
		group, err := s.menuDay(in.MenuUID, in.Day)
		if err != nil {
			return changes{}, err
		}
		return reorder("menuitems", group, in.ordering)
	})
	editTool(server, l, "reorder_menus", "Set the order of all menus.", func(s *snapshot, in ordering) (changes, error) {
		return reorder("menus", selectRows(s.Menus, nil), in)
	})
}
