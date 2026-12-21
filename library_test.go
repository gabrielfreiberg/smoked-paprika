package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSyncPublishesOnlyCompleteVersions(t *testing.T) {
	ctx := context.Background()
	var revision atomic.Int32
	var fetches atomic.Int32
	revision.Store(1)
	reached, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer example" {
			http.Error(w, "unauthorized", 401)
			return
		}
		var result any
		switch r.URL.Path {
		case "/sync/status/":
			result = record{"recipes": revision.Load()}
		case "/sync/recipes/":
			result = []record{{"uid": "a", "hash": "v1"}, {"uid": "b", "hash": "v2"}}
			if revision.Load() > 1 {
				result = []record{{"uid": "a", "hash": "v3"}}
			}
		case "/sync/categories/":
			result = []record{{"uid": "green", "name": "Salads"}}
		case "/sync/photos/":
			result = []record{}
		case "/sync/recipe/a/":
			fetches.Add(1)
			if revision.Load() > 1 {
				http.Error(w, "not found", 404)
				return
			}
			result = record{"uid": "a", "hash": "v1", "name": "Mixed greens", "ingredients": "basil", "categories": []string{"green"}}
		case "/sync/recipe/b/":
			fetches.Add(1)
			close(reached)
			<-release
			result = record{"uid": "b", "hash": "v2", "name": "Old", "in_trash": true}
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(record{"result": result})
	}))
	defer srv.Close()
	l := &library{cloud: newCloud("example", "", ""), cacheDir: t.TempDir()}
	l.cloud.base = srv.URL + "/"
	done := make(chan error)
	go func() { done <- l.refresh(ctx, false) }()
	<-reached
	_, err := l.load()
	close(release)
	if err == nil || !strings.Contains(err.Error(), "loading") {
		t.Fatal("initial sync exposed partial data")
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	s, _ := l.load()
	res, err := s.list(filter{Name: "green", Ingredient: "BASIL", Category: "salads", Limit: 1}, 0)
	if err != nil || res["total"] != 1 || len(s.recipes) != 2 || len(s.index) != 1 {
		t.Fatal("incorrect search or trash filtering")
	}
	restarted := &library{cloud: l.cloud, cacheDir: l.cacheDir}
	if err = restarted.refresh(ctx, false); err != nil || fetches.Load() != 2 {
		t.Fatalf("restart failed to use matching records: %v", err)
	}
	revision.Store(2)
	if err = l.refresh(ctx, false); err == nil || l.current.Load() != s {
		t.Fatal("failed refresh should keep the previous complete snapshot")
	}
}

func TestHTTPAccess(t *testing.T) {
	h := handler(&library{}, "secret")
	for _, tc := range []struct {
		key, origin string
		status      int
	}{
		{"", "", 401}, {"Bearer wrong", "", 401}, {"Bearer secret", "https://other.example", 403}, {"Bearer secret", "", 200},
	} {
		req := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
		req.Header.Set("Authorization", tc.key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("status %d want %d: %s", w.Code, tc.status, w.Body.String())
		}
	}
}
