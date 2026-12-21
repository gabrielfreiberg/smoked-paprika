package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Exercise the generated MCP schemas and handlers, without any live credentials.
func fixtureClient(t *testing.T, l *library) *mcp.ClientSession {
	t.Helper()
	a, b := mcp.NewInMemoryTransports()
	server, err := serverFor(l).Connect(t.Context(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "fixtures", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callTool(t *testing.T, session *mcp.ClientSession, tool string, args record) record {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("%s: %v", tool, result.GetError())
	}
	return result.StructuredContent.(map[string]any)
}

func TestSearchAndCookbookTools(t *testing.T) {
	s := &snapshot{
		categories: []record{{"uid": "cat", "name": "Dinner"}},
		cookbooks:  []record{{"uid": "one", "name": "Home", "is_default": true, "owner_uid": "hidden"}, {"uid": "two", "name": "Weekend"}},
		membership: []record{{"recipe_uid": "b", "cookbook_uid": "two"}},
		recipes: map[string]record{
			"b": {"name": "Soup", "ingredients": "Leek", "directions": "Simmer slowly", "notes": "Freezes well",
				"description": "A classic", "source": "Kitchen", "categories": []any{"cat"},
				"rating": json.Number("5"), "on_favorites": true, "is_pinned": true,
				"created": "2025-06-01 00:00:00", "total_time": "2 hours", "total_minutes": json.Number("30"),
				"prep_time": "10 min", "cook_time": "15–20 minutes"},
			"c": {"name": "soup", "rating": 5, "cookbook_uid": "two", "created": "2026-01-02 00:00:00", "on_favorites": true, "prep_time": "overnight"},
			"a": {"name": "Apple", "rating": 2, "created": "2026-01-01 00:00:00", "is_pinned": true, "cook_minutes": 0},
			"t": {"name": "Trashed", "in_trash": true, "rating": 5},
			"d": {"name": "Gone", "in_trash": true, "deleted": true},
		},
	}
	s.buildIndex()
	l := &library{}
	l.current.Store(s)
	client := fixtureClient(t, l)
	books := callTool(t, client, "list_cookbooks", record{})["cookbooks"].([]any)
	if len(books) != 2 || books[0].(map[string]any)["owner_uid"] != nil {
		t.Fatal("unexpected cookbook listing")
	}
	for _, tc := range []struct {
		tool string
		args record
		ids  string
	}{
		{"search_recipes", record{}, "abc"},
		{"search_recipes", record{"query": "SIMMER"}, "b"},
		{"search_recipes", record{"query": "freezes"}, "b"},
		{"search_recipes", record{"query": "classic"}, "b"},
		{"search_recipes", record{"query": "kitchen"}, "b"},
		{"search_recipes", record{"name": "soup", "ingredient": "leek", "directions": "slowly", "notes": "well", "description": "classic", "source": "kitchen", "category": "DINNER", "cookbook": "Weekend", "min_rating": 5, "favorites_only": true, "pinned_only": true, "max_total_minutes": 30, "max_prep_minutes": 10, "max_cook_minutes": 20}, "b"},
		{"search_recipes", record{"source": "Kitchen", "notes": "mismatch"}, ""},
		{"search_recipes", record{"max_prep_minutes": 9}, ""},
		{"search_recipes", record{"max_cook_minutes": 0}, "a"},
		{"search_recipes", record{"max_total_minutes": 29}, ""},
		{"search_recipes", record{"favorites_only": true}, "bc"},
		{"search_recipes", record{"pinned_only": true}, "ab"},
		{"search_recipes", record{"min_rating": 3}, "bc"},
		{"search_recipes", record{"sort": "rating"}, "bca"},
		{"search_recipes", record{"sort": "recent"}, "cab"},
		{"search_recipes", record{"sort": "recent", "offset": 1, "limit": 1}, "a"},
		{"search_recipes", record{"cookbook": "two"}, "bc"},
		{"list_recipes", record{"cookbook": "home"}, "a"},
		{"list_recipes", record{"cookbook": "WEEKEND"}, "bc"},
		{"list_trash", record{"cookbook": "one"}, "t"},
	} {
		out := callTool(t, client, tc.tool, tc.args)
		var ids strings.Builder
		for _, raw := range out["recipes"].([]any) {
			ids.WriteString(raw.(map[string]any)["id"].(string))
		}
		if ids.String() != tc.ids {
			t.Errorf("%s %v got %q want %q", tc.tool, tc.args, ids.String(), tc.ids)
		}
		if tc.args["offset"] != nil && (numericValue(out["total"]) != 3 || numericValue(out["next_offset"]) != 2) {
			t.Errorf("bad search pagination: %v", out)
		}
	}
	for _, args := range []record{{"sort": "random"}, {"min_rating": 6}, {"max_total_minutes": -1}, {"offset": -1}} {
		res, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_recipes", Arguments: args})
		if err == nil && !res.IsError {
			t.Errorf("accepted invalid filter %v", args)
		}
	}
}

func TestParseMinutes(t *testing.T) {
	for input, want := range map[string]int{
		"": -1, "overnight": -1, "15 minutes plus cooling": -1, "1/0 hours": -1, "-5 min": -1,
		"0 mins": 0, " 12 ": 12, "2 hrs, 5 min": 125, "1h30m": 90, "1:05": 65, "1:99": -1,
		"¼ hour": 15, "1½ hours": 90, "1 1/2 hrs": 90, "1-1/2 hours": 90, "0.5 hr": 30,
		"15 to 20 mins": 20, "10-15 minutes": 15, "1 DAY and 2 hrs": 1560,
	} {
		if got := parseMinutes(input); got != want {
			t.Errorf("%q: got %d want %d", input, got, want)
		}
	}
}
