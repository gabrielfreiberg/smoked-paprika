package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

// Model separate cloud collections and decode the multipart request, without
// holding references to the server's immutable read snapshot.
type plannerFixture struct {
	data     map[string][]record
	posts    []string
	ignore   string
	revision revision
	onNotify func()
}

func setupPlanner(t *testing.T) (*plannerFixture, *library, *mcp.ClientSession) {
	t.Helper()
	f := &plannerFixture{data: map[string][]record{
		"categories":        {{"uid": "c", "name": "Root"}, {"uid": "k", "name": "Child", "parent_uid": "c"}, {"uid": "leaf", "name": "Leaf", "parent_uid": "k"}, {"uid": "side", "name": "Other"}, {"uid": "other", "cookbook_uid": "b2", "name": "Far"}},
		"cookbooks":         {{"uid": "b", "name": "Home", "is_default": true}, {"uid": "b2", "name": "Extra"}},
		"recipes/cookbooks": {}, "photos": {},
		"recipes":   {{"uid": "r", "hash": "first"}, {"uid": "s", "hash": "second"}},
		"recipe/r":  {{"uid": "r", "name": "Test stew", "hash": "first", "categories": []string{"leaf", "side"}, "photo_url": "secret", "in_trash": false}},
		"recipe/s":  {{"uid": "s", "name": "Unused", "hash": "second", "categories": []string{}}},
		"mealtypes": {{"uid": "evening", "name": "Dinner", "original_type": 2, "order_flag": 1, "export_time": 64800, "export_all_day": false}, {"uid": "morning", "name": "Breakfast", "order_flag": 0, "original_type": 0, "export_all_day": true}},
		"meals":     {}, "menus": {}, "menuitems": {},
	}}
	c := newCloud("example", "", "")
	c.pace = rate.NewLimiter(rate.Inf, 1)
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		path := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/api/v3/sync/"), "/")
		rows, ok := f.data[path]
		if !ok && path != "status" && path != "notify" {
			t.Errorf("unexpected path %s", path)
		}
		var result any = rows
		switch req.Method {
		case "GET":
			if path == "status" {
				result = f.revision
			}
			if strings.HasPrefix(path, "recipe/") {
				result = rows[0]
			}
		case "POST":
			result = true
			f.posts = append(f.posts, path)
			if path == "notify" {
				if f.onNotify != nil {
					f.onNotify()
				}
				break
			}
			form, err := req.MultipartReader()
			if err != nil {
				return nil, err
			}
			part, err := form.NextPart()
			if err != nil {
				return nil, err
			}
			if part.FormName() != "data" || part.FileName() != "file" {
				t.Error("invalid form")
			}
			z, err := gzip.NewReader(part)
			if err != nil {
				return nil, err
			}
			defer z.Close()
			dec := json.NewDecoder(z)
			if path == "recipe/r" {
				var r record
				if err := dec.Decode(&r); err != nil {
					return nil, err
				}
				f.data[path] = []record{r}
				break
			}
			var changes []record
			if err := dec.Decode(&changes); err != nil {
				return nil, err
			}
			if len(changes) == 0 {
				t.Error("empty POST")
			}
			if f.ignore == path {
				break
			}
			for _, change := range changes {
				if path == "mealtypes" && change["deleted"] != true && change["original_type"] == nil {
					change["original_type"] = 0
				}
				if change["uid"] == "" || change["kind"] != nil || change["meal_type"] != nil {
					t.Error("invalid wire data")
				}
				idx := slices.IndexFunc(rows, func(r record) bool { return r["uid"] == change["uid"] })
				if change["deleted"] == true {
					if idx < 0 || len(change) != 2 {
						t.Error("unexpected tombstone")
						continue
					}
					rows = slices.Delete(rows, idx, idx+1)
				} else if idx < 0 {
					rows = append(rows, change)
				} else {
					rows[idx] = change
				}
			}
			f.data[path] = rows
		default:
			t.Errorf("unexpected method %s", req.Method)
		}
		raw, _ := json.Marshal(record{"result": result})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	l := &library{cloud: c, zone: zone, weekStart: time.Monday}
	if err := l.refresh(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	return f, l, fixtureClient(t, l)
}

func TestPlannerOnlyRefreshBeforeWrite(t *testing.T) {
	f, l, c := setupPlanner(t)
	id := callTool(t, c, "create_meal", record{"date": "2027-04-01", "meal_type": "Dinner", "note": "A"}).str("uid")
	before := l.current.Load()
	f.data["meals"][0]["name"] = "Revised remotely"
	f.revision.Meals++
	callTool(t, c, "move_meal", record{"uid": id, "date": "2027-04-02"})
	if f.data["meals"][0]["name"] != "Revised remotely" || before.schedule[0]["name"] != "A" || before.schedule[0]["date"] != "2027-04-01 00:00:00" {
		t.Fatal("overwrote another device's edit or mutated the old snapshot")
	}
	f.revision.MenuItems++
	f.data["menuitems"] = nil
	last := l.current.Load()
	if err := l.refresh(t.Context(), false); err == nil || l.current.Load() != last {
		t.Fatal("incomplete planner refresh overwrote the published snapshot")
	}
}

func refuse(t *testing.T, client *mcp.ClientSession, name string, args record) {
	t.Helper()
	res, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err == nil && !res.IsError {
		t.Fatalf("accepted invalid %s %v", name, args)
	}
}

func TestCategoryManagement(t *testing.T) {
	f, l, c := setupPlanner(t)
	before := l.current.Load()
	for _, tc := range []struct {
		args  record
		total int
	}{
		{record{"category": "Root"}, 0},
		{record{"category": "Root", "include_subcategories": true}, 1},
		{record{"categories": []string{"Child", "Other"}, "category_match": "all"}, 0},
		{record{"categories": []string{"Child", "Other"}, "category_match": "all", "include_subcategories": true}, 1},
		{record{"categories": []string{"Child", "Other"}}, 1},
		{record{"exclude_categories": []string{"Root"}, "include_subcategories": true}, 1},
		{record{"uncategorized": true}, 1},
	} {
		if out := callTool(t, c, "search_recipes", tc.args); numericValue(out["total"]) != tc.total {
			t.Fatal(tc.args, out)
		}
	}
	tree := callTool(t, c, "list_categories", record{"hierarchical": true, "counts": true, "cookbook": "Home"})
	if len(tree["categories"].([]any)) != 2 {
		t.Fatal(tree)
	}
	if got := callTool(t, c, "get_category", record{"uid": "leaf"}); numericValue(got["recipe_count"]) != 1 {
		t.Fatal(got)
	}
	refuse(t, c, "move_category", record{"uid": "c", "parent_uid": "leaf"})
	refuse(t, c, "move_category", record{"uid": "k", "parent_uid": "other"})
	refuse(t, c, "delete_category", record{"uid": "k"})
	refuse(t, c, "delete_category", record{"uid": "side"})
	refuse(t, c, "delete_category", record{"uid": "Trash", "confirm": true})
	refuse(t, c, "reorder_categories", record{"uids": []string{"side", "side"}})
	refuse(t, c, "categorize_recipe", record{"id": "r", "add": []string{"other"}})
	preview := callTool(t, c, "delete_category", record{"uid": "k", "preview": true})
	if len(preview["children_to_root"].([]any)) != 1 || len(f.posts) > 0 {
		t.Fatal(preview, f.posts)
	}
	callTool(t, c, "delete_category", record{"uid": "k", "confirm": true})
	if byID(f.data["categories"], "leaf")["parent_uid"] != nil || byID(before.categories, "leaf")["parent_uid"] != "k" || !slices.Equal(f.posts, []string{"categories", "notify"}) {
		t.Fatal("deletion must only detach children and remove the parent")
	}
	callTool(t, c, "move_category", record{"uid": "leaf", "parent_uid": "c"})
	callTool(t, c, "reorder_categories", record{"uids": []string{"side", "c"}})
	if numericValue(byID(f.data["categories"], "c")["order_flag"]) != 1 {
		t.Fatal("wrong custom order")
	}
	callTool(t, c, "categorize_recipe", record{"id": "r", "add": []string{"c"}, "remove": []string{"side"}})
	if !slices.Equal(f.data["recipe/r"][0]["categories"].([]any), []any{"leaf", "c"}) {
		t.Fatal("lost assignment")
	}
}

func TestMealsTypesAndCalendar(t *testing.T) {
	f, l, c := setupPlanner(t)
	refuse(t, c, "delete_meal_type", record{"uid": "morning"})
	refuse(t, c, "create_meal_type", record{"name": "Test", "export_time": "24:00"})
	refuse(t, c, "create_meal", record{"date": "2027-02-29", "meal_type": "Dinner", "note": "a"})
	refuse(t, c, "create_meal", record{"date": "2027-03-13", "meal_type": "Dinner", "note": "a", "recipe_uid": "r"})
	refuse(t, c, "create_meal", record{"date": "2027-03-13", "meal_type": "Dinner", "recipe_uid": "r", "scale": "1/0"})
	if len(f.posts) != 0 {
		t.Fatal("invalid inputs caused writes")
	}
	custom := callTool(t, c, "create_meal_type", record{"name": "Tea", "color": "#aabbcc", "export_time": "15:15"}).str("uid")
	callTool(t, c, "update_meal_type", record{"uid": custom, "name": "Tea time", "export_all_day": true})
	callTool(t, c, "reorder_meal_types", record{"uids": []string{custom, "morning", "evening"}})
	types := callTool(t, c, "list_meal_types", record{})["meal_types"].([]any)
	if types[0].(map[string]any)["uid"] != custom || numericValue(types[0].(map[string]any)["export_time"]) != 54900 {
		t.Fatal(types)
	}
	m := callTool(t, c, "create_meal", record{"date": "2027-03-13", "meal_type": "Tea time", "recipe_uid": "r", "scale": 2})
	id := m.str("uid")
	before := l.current.Load()
	if r := byID(before.Meals, id); r["scale"] != "2/1" || numericValue(r["type"]) != 0 || r["type_uid"] != custom || r["date"] != "2027-03-13 00:00:00" {
		t.Fatal(r)
	}
	refuse(t, c, "delete_meal_type", record{"uid": custom})
	refuse(t, c, "update_meal", record{"uid": id, "text": "replace recipe"})
	callTool(t, c, "update_meal", record{"uid": id, "scale": "50%", "meal_type": "Dinner"})
	callTool(t, c, "delete_meal_type", record{"uid": custom})
	got := callTool(t, c, "get_meal", record{"uid": id})
	if got["scale"] != "1/2" || got["recipe"].(map[string]any)["photo_url"] != nil || before.Meals[0]["scale"] != "2/1" {
		t.Fatal(got)
	}
	copied := callTool(t, c, "copy_meal", record{"uid": id, "date": "2027-03-14"})
	if copied["uid"] == id {
		t.Fatal("copy kept same UID")
	}
	note := callTool(t, c, "create_meal", record{"date": "2027-03-14", "meal_type": "Breakfast", "note": "a,\r\nEND:VEVENT;" + strings.Repeat("é", 80)})
	view := record{"view": "week", "date": "2027-03-14"}
	out := callTool(t, c, "get_meal_plan", view)
	if out["start_date"] != "2027-03-08" || out["end_date"] != "2027-03-14" || numericValue(out["total"]) != 3 {
		t.Fatal(out)
	}
	view["format"] = "ical"
	ics := callTool(t, c, "export_meal_plan", view).str("content")
	for _, term := range []string{"DTSTART:20270313T230000Z", "DTSTART:20270314T220000Z", "DTSTART;VALUE=DATE:20270314", `a\,\nEND:VEVENT\;`} {
		if !strings.Contains(ics, term) {
			t.Fatal(term, ics)
		}
	}
	for _, line := range strings.Split(ics, "\r\n") {
		if len(line) > 75 || !utf8.ValidString(line) {
			t.Fatal(line)
		}
	}
	view["format"] = "markdown"
	if !strings.Contains(callTool(t, c, "export_meal_plan", view).str("content"), "Test stew") {
		t.Fatal("missing meal")
	}
	found := callTool(t, c, "search_meals", record{"query": "STEW", "cookbook": "home", "category": "Leaf", "meal_type": "evening", "kind": "recipe", "sort": "desc", "limit": 1})
	if numericValue(found["next_offset"]) != 1 || found["meals"].([]any)[0].(map[string]any)["uid"] != copied["uid"] {
		t.Fatal(found)
	}
	h := callTool(t, c, "get_meal_history", record{"end_date": "2027-03-14", "include_unscheduled": true})
	if numericValue(h["total"]) != 2 || numericValue(h["recipes"].([]any)[0].(map[string]any)["count"]) != 2 {
		t.Fatal(h)
	}
	moved := callTool(t, c, "move_meal", record{"uid": note["uid"], "date": "2027-03-13", "meal_type": "Dinner"})
	if moved["uid"] != note["uid"] {
		t.Fatal("move changed UID")
	}
	callTool(t, c, "reorder_meals", record{"date": "2027-03-13", "meal_type": "Dinner", "uids": []any{note["uid"], id}})
	callTool(t, c, "delete_meal", record{"uid": note["uid"]})
	if len(f.data["meals"]) != 2 {
		t.Fatal("wrong deletion scope")
	}
}

func TestBulkAndMenus(t *testing.T) {
	f, l, c := setupPlanner(t)
	a := record{"date": "2027-11-06", "meal_type": "Dinner", "recipe_uid": "r", "scale": "3/2"}
	b := record{"date": "2027-11-08", "meal_type": "Dinner", "ingredient": "Lime"}
	refuse(t, c, "create_meal_plan", record{"meals": []record{a, {"date": "bad", "meal_type": "Dinner", "note": "x"}}})
	callTool(t, c, "create_meal_plan", record{"meals": []record{a, b}, "preview": true})
	if len(f.posts) > 0 {
		t.Fatal(f.posts)
	}
	callTool(t, c, "create_meal_plan", record{"meals": []record{a, b}})
	dates := record{"start_date": "2027-11-06", "end_date": "2027-11-08"}
	copyArgs := maps.Clone(dates)
	copyArgs["target_start_date"] = "2027-11-10"
	callTool(t, c, "copy_meal_plan", copyArgs)
	if l.current.Load().schedule[3]["date"] != "2027-11-12 00:00:00" {
		t.Fatal("lost empty day across DST")
	}
	args := maps.Clone(dates)
	args["name"] = "Weekend"
	id := callTool(t, c, "save_meal_plan_as_menu", args).str("uid")
	before := l.current.Load()
	if !slices.Equal(f.posts[len(f.posts)-3:], []string{"menus", "menuitems", "notify"}) {
		t.Fatal(f.posts)
	}
	refuse(t, c, "update_menu", record{"uid": id, "days": 2})
	callTool(t, c, "update_menu", record{"uid": id, "days": 4, "notes": "Sample"})
	item := callTool(t, c, "add_menu_item", record{"menu_uid": id, "day": 2, "note": "Hi"}).str("uid")
	refuse(t, c, "apply_menu", record{"uid": id, "start_date": "2027-11-06"})
	callTool(t, c, "update_menu_item", record{"uid": item, "day": 1, "text": "Other", "meal_type": "Dinner"})
	callTool(t, c, "reorder_menu_items", record{"menu_uid": id, "day": 1, "uids": []any{item, before.items(id)[0]["uid"]}})
	dup := callTool(t, c, "duplicate_menu", record{"uid": id, "name": "Extra"}).str("uid")
	if before.items(id)[0]["menu_uid"] != id || l.current.Load().items(dup)[0]["uid"] == item {
		t.Fatal("duplicate modified original")
	}
	if got := callTool(t, c, "list_menus", record{"query": "lime"}); numericValue(got["total"]) != 2 {
		t.Fatal(got)
	}
	callTool(t, c, "reorder_menus", record{"uids": []string{dup, id}})
	info := callTool(t, c, "get_menu", record{"uid": dup})
	if len(info["items"].([]any)) != 3 {
		t.Fatal(info)
	}
	callTool(t, c, "delete_menu_item", record{"uid": item})
	preview := callTool(t, c, "apply_menu", record{"uid": id, "start_date": "2027-11-06", "preview": true})
	if len(preview["conflicts"].([]any)) != 2 || len(f.data["meals"]) != 4 {
		t.Fatal(preview)
	}
	callTool(t, c, "apply_menu", record{"uid": id, "start_date": "2027-11-15"})
	if got := l.current.Load().schedule; len(got) != 6 || got[4]["scale"] != "3/2" || got[5]["date"] != "2027-11-17 00:00:00" {
		t.Fatal(got)
	}
	refuse(t, c, "delete_menu", record{"uid": id})
	callTool(t, c, "delete_menu", record{"uid": id, "confirm": true})
	if len(f.data["meals"]) != 6 || !slices.Equal(f.posts[len(f.posts)-3:], []string{"menuitems", "menus", "notify"}) {
		t.Fatal(f.posts)
	}
	p := callTool(t, c, "clear_meal_plan", dates)
	dates["confirmation"] = p["confirmation"]
	callTool(t, c, "create_meal", a)
	refuse(t, c, "clear_meal_plan", dates)
	if len(f.data["meals"]) != 7 {
		t.Fatal("stale preview removed entries")
	}
	delete(dates, "confirmation")
	dates["confirmation"] = callTool(t, c, "clear_meal_plan", dates)["confirmation"]
	callTool(t, c, "clear_meal_plan", dates)
	if len(f.data["meals"]) != 4 || len(f.data["menuitems"]) != 3 {
		t.Fatal("wrong range or menu cascade")
	}
}

func TestPartialCollectionWrite(t *testing.T) {
	f, l, c := setupPlanner(t)
	id := callTool(t, c, "create_menu", record{"name": "Test"}).str("uid")
	callTool(t, c, "add_menu_item", record{"menu_uid": id, "day": 1, "note": "Test"})
	before := l.current.Load()
	f.ignore = "menuitems"
	refuse(t, c, "duplicate_menu", record{"uid": id, "name": "Copy"})
	if before != l.current.Load() || len(f.data["menus"]) != 2 || len(f.data["menuitems"]) != 1 || f.posts[len(f.posts)-1] != "notify" {
		t.Fatal("unconfirmed menu published, retried, or missing notification")
	}
}

func TestMenuChangedDuringNotification(t *testing.T) {
	f, l, c := setupPlanner(t)
	id := callTool(t, c, "create_menu", record{"name": "Test"}).str("uid")
	callTool(t, c, "add_menu_item", record{"menu_uid": id, "day": 1, "note": "Test"})
	before := l.current.Load()
	f.onNotify = func() {
		f.data["menuitems"] = f.data["menuitems"][:1]
	}
	refuse(t, c, "duplicate_menu", record{"uid": id, "name": "Disappearing items"})
	if before != l.current.Load() || len(f.data["menus"]) != 2 {
		t.Fatal("reported or published an inconsistent menu")
	}
}
