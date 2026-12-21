package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
		case "/sync/photos/", "/sync/cookbooks/", "/sync/recipes/cookbooks/",
			"/sync/meals/", "/sync/mealtypes/", "/sync/menus/", "/sync/menuitems/":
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
	res, err := s.list(filter{Name: "green", Ingredient: "BASIL", Category: "salads", Limit: 1}, false)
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

func TestUnauthenticatedBind(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "127.0.0.2", "::1", "localhost"} {
		srv, err := newHTTPServer(&library{}, host, 8080, "")
		if err != nil {
			t.Errorf("loopback %q: %v", host, err)
			continue
		}
		addr, err := netip.ParseAddrPort(srv.Addr)
		if err != nil || !addr.Addr().IsLoopback() || addr.Port() != 8080 {
			t.Errorf("expected pinned loopback address for %q, got %q", host, srv.Addr)
		}
	}
	for _, host := range []string{"", "0.0.0.0", "::", "192.168.1.10", "2001:db8::1", "::ffff:192.168.1.10"} {
		for _, secret := range []string{"", " \t "} {
			_, err := newHTTPServer(&library{}, host, 8080, secret)
			if err == nil || !strings.Contains(err.Error(), "MCP_BEARER_TOKEN") {
				t.Errorf("expected missing or blank token rejection for %q, got %v", host, err)
			}
		}
	}
}

func TestHTTPAccess(t *testing.T) {
	for _, tc := range []struct {
		host, secret, key, origin string
		status                    int
	}{
		{"127.0.0.1", "", "", "", 200},
		{"127.0.0.1", "secret", "", "", 401},
		{"0.0.0.0", "secret", "", "", 401},
		{"::", "secret", "Bearer wrong", "", 401},
		{"192.168.1.10", "secret", "Bearer secret", "https://other.example", 403},
		{"0.0.0.0", "secret", "Bearer secret", "", 200},
	} {
		srv, err := newHTTPServer(&library{}, tc.host, 8080, tc.secret)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
		req.Header.Set("Authorization", tc.key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("host %q: status %d want %d: %s", tc.host, w.Code, tc.status, w.Body.String())
		}
	}
}
