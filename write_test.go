package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"golang.org/x/time/rate"
)

// Serve only the routes these edits need. Decode the real multipart body,
// independently of the production serializer, and model cloud read-back.
type editFixture struct {
	recipe      record
	categories  []record
	calls       []string
	ignoreWrite bool
	photo       []byte
}

func (f *editFixture) library(t *testing.T) *library {
	t.Helper()
	c := newCloud("example", "", "")
	c.pace = rate.NewLimiter(rate.Inf, 1)
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(req.URL.Path, "/api/v3/sync/")
		call := req.Method + " " + path
		f.calls = append(f.calls, call)
		var result any = true
		switch call {
		case "GET recipe/r/":
			result = f.recipe
		case "GET categories/":
			result = f.categories
		case "POST notify/":
			if req.ContentLength != 0 {
				t.Error("notification must be empty")
			}
		case "POST recipe/r/", "POST categories/":
			multipart, err := req.MultipartReader()
			if err != nil {
				return nil, err
			}
			p, err := multipart.NextPart()
			if err != nil {
				return nil, err
			}
			if p.FormName() != "data" || p.FileName() != "file" || p.Header.Get("Content-Type") != "application/octet-stream" {
				t.Error("unexpected data part")
			}
			z, err := gzip.NewReader(p)
			if err != nil {
				return nil, err
			}
			data, err := io.ReadAll(z)
			z.Close()
			if err != nil {
				return nil, err
			}
			if path == "categories/" {
				var changes []record
				if err := json.Unmarshal(data, &changes); err != nil || len(changes) != 1 || changes[0]["deleted"] != nil {
					return nil, fmt.Errorf("expected just one category")
				}
				change := changes[0]
				if !f.ignoreWrite {
					idx := slices.IndexFunc(f.categories, func(c record) bool { return c["uid"] == change["uid"] })
					if idx < 0 {
						f.categories = append(f.categories, change)
					} else {
						f.categories[idx] = change
					}
				}
			} else {
				var change record
				if err := json.Unmarshal(data, &change); err != nil {
					return nil, err
				}
				if change["uid"] != "r" || change["hash"] == f.recipe["hash"] || change["deleted"] != nil || change["photo_url"] != nil {
					t.Error("invalid recipe payload")
				}
				if change["photo"] != f.recipe["photo"] {
					img, err := multipart.NextPart()
					if err != nil {
						return nil, err
					}
					if img.FormName() != "photo_upload" || img.Header.Get("Content-Type") != "image/jpeg" || img.FileName() != change["photo"] {
						t.Error("invalid photo part")
					}
					f.photo, err = io.ReadAll(img)
					if err != nil {
						return nil, err
					}
				}
				if !f.ignoreWrite {
					f.recipe = change
				}
			}
			if _, err := multipart.NextPart(); err != io.EOF {
				t.Error("unexpected multipart data")
			}
		default:
			t.Errorf("unexpected write fixture request: %s", call)
			return nil, fmt.Errorf("unexpected request")
		}
		data, _ := json.Marshal(record{"result": result})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	l := &library{cloud: c, cacheDir: t.TempDir()}
	s := &snapshot{recipes: map[string]record{"r": maps.Clone(f.recipe)}, categories: slices.Clone(f.categories)}
	s.buildIndex()
	l.current.Store(s)
	return l
}

func TestRestoreAndRefuseInvalidTransitions(t *testing.T) {
	f := &editFixture{recipe: record{"uid": "r", "hash": "old", "in_trash": true, "name": "MCP TEST", "photo_url": "signed"}}
	l := f.library(t)
	old := l.current.Load()
	f.recipe["notes"] = "new on another device"
	client := fixtureClient(t, l)
	result := callTool(t, client, "restore_recipe", record{"id": "r"})
	if result["notified"] != true || result["in_trash"] != false || f.recipe["notes"] != "new on another device" ||
		len(old.trash) != 1 || len(l.current.Load().index) != 1 || len(l.current.Load().trash) != 0 {
		t.Fatal("restore lost data or published an incorrect snapshot")
	}
	if strings.Join(f.calls, ",") != "GET recipe/r/,POST recipe/r/,GET recipe/r/,POST notify/" {
		t.Fatalf("restore request order: %v", f.calls)
	}
	for _, deleted := range []bool{false, true} {
		f.calls = nil
		f.recipe["deleted"], f.recipe["in_trash"] = deleted, deleted
		if _, err := l.write(t.Context(), recipeEdit{action: restoreRecipe, id: "r"}); err == nil || len(f.calls) != 1 {
			t.Fatal("restore must reject active recipes and tombstones without posting")
		}
	}
}

func TestCategoryEdits(t *testing.T) {
	f := &editFixture{
		recipe: record{"uid": "r", "name": "MCP TEST", "categories": []any{"child"}},
		categories: []record{
			{"uid": "root", "name": "Parent", "cookbook_uid": "book"},
			{"uid": "child", "name": "Child", "order_flag": 4, "parent_uid": "root", "cookbook_uid": "book"},
		},
	}
	l := f.library(t)
	client := fixtureClient(t, l)
	before := l.current.Load()
	created := callTool(t, client, "create_category", record{"name": "Test", "parent_uid": "root"})
	child := categoryByID(f.categories, created.str("uid"))
	if created["notified"] != true || child["cookbook_uid"] != "book" || child["parent_uid"] != "root" ||
		numericValue(child["order_flag"]) != 5 || len(before.categories) != 2 {
		t.Fatal("category creation lost hierarchy, ordering or prior snapshot")
	}
	f.calls = nil
	f.categories[1] = maps.Clone(f.categories[1])
	f.categories[1]["order_flag"] = 9
	renamed := callTool(t, client, "rename_category", record{"uid": "child", "name": "Renamed"})
	child = categoryByID(f.categories, "child")
	if renamed["notified"] != true || child["name"] != "Renamed" || numericValue(child["order_flag"]) != 9 ||
		child["parent_uid"] != "root" || child["cookbook_uid"] != "book" || before.categories[1]["name"] != "Child" {
		t.Fatal("rename should change just the name on the latest record")
	}
	if strings.Join(f.calls, ",") != "GET categories/,POST categories/,GET categories/,POST notify/" {
		t.Fatalf("category request order: %v", f.calls)
	}
	if got := callTool(t, client, "search_recipes", record{"category": "Renamed"}); numericValue(got["total"]) != 1 {
		t.Fatal("renamed category not reflected in search")
	}
	f.calls = nil
	for _, args := range [][3]string{{"", "New", "missing"}, {"unknown", "New", ""}, {"", "  ", ""}} {
		if _, err := l.saveCategory(t.Context(), args[0], args[1], args[2]); err == nil {
			t.Fatal("invalid category accepted")
		}
	}
	if strings.Contains(strings.Join(f.calls, ","), "POST") {
		t.Fatal("invalid category was posted")
	}
}

func TestUnconfirmedWritesDoNotPublish(t *testing.T) {
	f := &editFixture{recipe: record{"uid": "r", "hash": "old", "in_trash": true}, categories: []record{{"uid": "c", "name": "Old"}}, ignoreWrite: true}
	l := f.library(t)
	old := l.current.Load()
	if _, err := l.saveCategory(t.Context(), "c", "New", ""); err == nil {
		t.Error("unconfirmed rename succeeded")
	}
	if _, err := l.write(t.Context(), recipeEdit{action: restoreRecipe, id: "r"}); err == nil {
		t.Error("unconfirmed restore succeeded")
	}
	if l.current.Load() != old || slices.Contains(f.calls, "POST notify/") {
		t.Error("published an unconfirmed edit")
	}
}

func fixturePNG(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestReplaceMainPhoto(t *testing.T) {
	f := &editFixture{recipe: record{"uid": "r", "hash": "old", "in_trash": false, "name": "MCP TEST", "photo": "old.jpg", "photo_large": "gallery.jpg", "photo_url": "signed", "notes": "keep"}}
	l := f.library(t)
	client := fixtureClient(t, l)
	result := callTool(t, client, "set_recipe_photo", record{"id": "r", "image_base64": base64.StdEncoding.EncodeToString(fixturePNG(t))})
	want := fmt.Sprintf("%X", sha256.Sum256(f.photo))
	if result["notified"] != true || result["photo_hash"] != want || f.recipe["photo_hash"] != want || f.recipe["notes"] != "keep" ||
		f.recipe["photo_large"] != nil || http.DetectContentType(f.photo) != "image/jpeg" || !strings.HasSuffix(f.recipe.str("photo"), ".jpg") {
		t.Fatal("incorrect photo content, metadata or hash")
	}
	if strings.Join(f.calls, ",") != "GET recipe/r/,POST recipe/r/,GET recipe/r/,POST notify/" {
		t.Fatalf("photo request order: %v", f.calls)
	}
}
