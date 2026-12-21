package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/time/rate"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestBackupCoversTrashAndGallery(t *testing.T) {
	const img = "\xff\xd8\xffphoto"
	hash := fmt.Sprintf("%X", sha256.Sum256([]byte(img)))
	signed := "http://s3.amazonaws.com/example?Signature=private"
	main := record{"uid": "r", "hash": "a", "name": "MCP TEST", "in_trash": true, "photo_hash": hash, "photo_url": signed}
	photo := record{"uid": "p", "recipe_uid": "r", "hash": hash}
	paths := map[string]any{
		"status/":            record{"recipes": 1, "photos": 1},
		"recipes/":           []record{{"uid": "r", "hash": "a"}},
		"recipe/r/":          main,
		"categories/":        []record{},
		"cookbooks/":         []record{{"uid": "book", "name": "Test"}},
		"recipes/cookbooks/": []record{{"recipe_uid": "r", "cookbook_uid": "book"}},
		"photos/":            []record{photo},
		"meals/":             []record{{"uid": "m", "name": "Test"}},
		"mealtypes/":         []record{{"uid": "t"}},
		"menus/":             []record{{"uid": "template"}},
		"menuitems/":         []record{{"uid": "item", "menu_uid": "template"}},
		"photo/p/":           record{"photo_url": signed},
	}
	c := newCloud("test-token", "", "")
	c.pace = rate.NewLimiter(rate.Inf, 1)
	bad := true
	var downloads atomic.Int64
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var data string
		switch req.URL.Host {
		case "www.paprikaapp.com":
			result, ok := paths[strings.TrimPrefix(req.URL.Path, "/api/v3/sync/")]
			if !ok || req.Method != "GET" {
				return nil, fmt.Errorf("unexpected API request")
			}
			b, _ := json.Marshal(record{"result": result})
			data = string(b)
		case "s3.amazonaws.com":
			downloads.Add(1)
			if req.URL.Scheme != "https" || req.Header.Get("Authorization") != "" {
				t.Error("unsafe image download")
			}
			data = img
			if bad {
				data += "corrupt"
			}
		default:
			return nil, fmt.Errorf("unexpected host")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	l := &library{cloud: c, dir: t.TempDir(), cacheDir: t.TempDir()}
	if _, err := l.backup(context.Background()); err == nil {
		t.Fatal("accepted corrupt image")
	}
	if files, _ := os.ReadDir(l.dir); len(files) != 0 {
		t.Fatal("published partial backup")
	}
	bad = false
	result, err := l.backupTool(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	status, err := l.backupTool(context.Background(), true)
	if err != nil || status["status"] != "complete" || status["directory"] != result["directory"] {
		t.Fatalf("backup status: %v, %v", status, err)
	}
	data, err := os.ReadFile(filepath.Join(result.str("directory"), "library.json"))
	if err != nil {
		t.Fatal(err)
	}
	var a archive
	if json.Unmarshal(data, &a) != nil || len(a.Recipes) != 1 || len(a.Assets) != 2 ||
		a.Format != 2 || len(a.Meals) != 1 || len(a.MealTypes) != 1 || len(a.Menus) != 1 || len(a.MenuItems) != 1 || a.MenuItems[0]["menu_uid"] != "template" ||
		len(a.Cookbooks) != 1 || len(a.Membership) != 1 || a.Membership[0]["cookbook_uid"] != "book" ||
		a.Assets[0].File != a.Assets[1].File || strings.Contains(string(data), "Signature") {
		t.Fatal("incomplete archive or signed URL persisted")
	}
	before := downloads.Load()
	bad = true
	if _, err = l.backup(context.Background()); err != nil || downloads.Load() != before {
		t.Fatal("did not reuse an intact cached image")
	}
	if err = os.WriteFile(filepath.Join(l.cacheDir, "images", strings.ToLower(hash)), []byte("wrong content"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = l.backup(context.Background()); err == nil || downloads.Load() == before {
		t.Fatal("trusted a corrupt cached image instead of trying the cloud")
	}
}
