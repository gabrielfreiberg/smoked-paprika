package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func tool[I any](server *mcp.Server, l *library, name, description string, readOnly bool, fn func(context.Context, *snapshot, I) (record, error)) {
	// Optional edit fields may be omitted; null is not an edit operation.
	schema, err := jsonschema.For[I](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[scaleValue](): {AnyOf: []*jsonschema.Schema{{Type: "number"}, {Type: "string"}}},
		},
	})
	if err != nil {
		panic(err)
	}
	for _, field := range schema.Properties {
		if len(field.Types) == 2 && slices.Contains(field.Types, "null") {
			for _, kind := range field.Types {
				if kind != "null" {
					field.Type = kind
				}
			}
			field.Types = nil
		}
	}
	t := &mcp.Tool{Name: name, Description: description, InputSchema: schema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly}}
	mcp.AddTool(server, t, func(ctx context.Context, _ *mcp.CallToolRequest, input I) (*mcp.CallToolResult, any, error) {
		s, err := l.load()
		if err != nil {
			return nil, nil, err
		}
		out, err := fn(ctx, s, input)
		return nil, out, err
	})
}

func serverFor(l *library) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "smoked-paprika", Version: "1.0.0"}, nil)
	tool(s, l, "search_recipes", "Search active recipes case-insensitively. Filters are combined with AND. Returns short summaries with IDs.", true,
		func(_ context.Context, s *snapshot, in filter) (record, error) {
			if in.Limit == 0 {
				in.Limit = 10
			}
			if in.Limit > 50 {
				return nil, errors.New("search limit is 1–50")
			}
			return s.list(in, false)
		})
	tool(s, l, "get_recipe", "Get a full recipe by ID, including photo metadata. The uid field is the recipe ID.", true,
		func(_ context.Context, s *snapshot, in recipeID) (record, error) { return s.full(in.ID) })
	list := func(trash bool) func(context.Context, *snapshot, page) (record, error) {
		return func(_ context.Context, s *snapshot, in page) (record, error) {
			if in.Limit == 0 {
				in.Limit = 25
			}
			return s.list(filter{Category: in.Category, IncludeSubcategories: in.IncludeSubcategories, Cookbook: in.Cookbook, Limit: in.Limit, Offset: in.Offset}, trash)
		}
	}
	tool(s, l, "list_recipes", "List active recipes alphabetically. Pass next_offset as offset for the next page.", true, list(false))
	tool(s, l, "list_trash", "List only recipes in Trash, with IDs for restore_recipe. Pass next_offset as offset for the next page.", true, list(true))
	tool(s, l, "list_cookbooks", "List cookbook names, UIDs and the default flag for recipe filters.", true,
		func(_ context.Context, s *snapshot, _ struct{}) (record, error) {
			books := make([]record, 0, len(s.cookbooks))
			for _, b := range s.cookbooks {
				books = append(books, record{"uid": b["uid"], "name": b["name"], "is_default": b["is_default"]})
			}
			return record{"cookbooks": books}, nil
		})
	categoryTools(s, l)
	tool(s, l, "create_category", "Create one recipe category, optionally under an existing parent category.", false,
		func(ctx context.Context, _ *snapshot, in createCategoryInput) (record, error) {
			return l.saveCategory(ctx, "", in.Name, in.ParentUID, in.CookbookUID)
		})
	tool(s, l, "rename_category", "Rename one category by UID, preserving its parent, cookbook and assigned recipes.", false,
		func(ctx context.Context, _ *snapshot, in renameCategoryInput) (record, error) {
			if !validID(in.UID) {
				return nil, errors.New("invalid category UID")
			}
			return l.saveCategory(ctx, in.UID, in.Name, "", "")
		})
	tool(s, l, "create_recipe", "Create a new Paprika Cloud recipe. Returns its new ID.", false,
		func(ctx context.Context, _ *snapshot, in createInput) (record, error) {
			return l.write(ctx, recipeEdit{action: createRecipe, name: &in.Name, fields: in.Fields})
		})
	tool(s, l, "update_recipe", "Edit one active recipe by ID. Only supplied fields change; categories replaces the entire category list.", false,
		func(ctx context.Context, _ *snapshot, in updateInput) (record, error) {
			return l.write(ctx, recipeEdit{action: updateRecipe, id: in.ID, name: in.Name, fields: in.Fields})
		})
	tool(s, l, "delete_recipe", "Move one recipe to Paprika Trash. Undo with restore_recipe.", false,
		func(ctx context.Context, _ *snapshot, in recipeID) (record, error) {
			return l.write(ctx, recipeEdit{action: trashRecipe, id: in.ID})
		})
	tool(s, l, "restore_recipe", "Restore one recipe from Paprika Trash using its ID from list_trash.", false,
		func(ctx context.Context, _ *snapshot, in recipeID) (record, error) {
			return l.write(ctx, recipeEdit{action: restoreRecipe, id: in.ID})
		})
	tool(s, l, "set_recipe_photo", "Set the main photo on one active recipe. Supply exactly one of image_url or image_base64 (JPEG or PNG; 5 MiB, 16 megapixels maximum).", false, l.setRecipePhoto)
	plannerTools(s, l)
	tool(s, l, "backup_recipes", "Save a timestamped JSON snapshot of recipes including Trash, categories, cookbooks, photos, meals, types and menus. If running, check with status_only=true until complete.", false,
		func(ctx context.Context, _ *snapshot, in backupInput) (record, error) {
			return l.backupTool(ctx, in.StatusOnly)
		})
	return s
}

func handler(l *library, secret string) http.Handler {
	server := serverFor(l)
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 8 << 20}) // includes base64 expansion
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if secret != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="paprika-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		stream.ServeHTTP(w, r)
	})
	return http.NewCrossOriginProtection().Handler(mux)
}

func newHTTPServer(l *library, host string, port int, secret string) (*http.Server, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if strings.TrimSpace(secret) != secret {
		return nil, errors.New("MCP_BEARER_TOKEN must not have leading or trailing whitespace")
	}
	if secret == "" {
		resolved, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			return nil, err
		}
		if !resolved.IP.IsLoopback() {
			return nil, errors.New("MCP_BEARER_TOKEN is required when HOST is not a loopback address")
		}
		// Bind the checked IP so a second DNS lookup can't change the address.
		addr = resolved.String()
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler(l, secret),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}, nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	if len(os.Args) != 1 {
		log.Fatal("configure with environment variables only")
	}
	c := newCloud(os.Getenv("PAPRIKA_TOKEN"), os.Getenv("PAPRIKA_EMAIL"), os.Getenv("PAPRIKA_PASSWORD"))
	if c.token == "" && (c.email == "" || c.password == "") {
		log.Fatal("set PAPRIKA_TOKEN or PAPRIKA_EMAIL and PAPRIKA_PASSWORD")
	}
	interval, err := time.ParseDuration(env("SYNC_INTERVAL", "5m"))
	if err != nil || interval <= 0 {
		log.Fatal("SYNC_INTERVAL must be a positive duration")
	}
	port, err := strconv.Atoi(env("PORT", "8080"))
	if err != nil || port < 1 || port > 65535 {
		log.Fatal("PORT must be 1–65535")
	}
	l := &library{cloud: c, dir: env("BACKUP_DIR", "./backups"), cacheDir: env("CACHE_DIR", "./cache")}
	l.zone, err = time.LoadLocation(env("TIMEZONE", "UTC"))
	if err != nil {
		log.Fatal("TIMEZONE must be an IANA time zone")
	}
	switch strings.ToLower(env("WEEK_START", "monday")) {
	case "monday":
		l.weekStart = time.Monday
	case "sunday":
		l.weekStart = time.Sunday
	default:
		log.Fatal("WEEK_START must be monday or sunday")
	}
	srv, err := newHTTPServer(l, env("HOST", "127.0.0.1"), port, os.Getenv("MCP_BEARER_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(l.cacheDir, 0700); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go l.run(ctx, interval)
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := srv.Shutdown(drain); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()
	log.Printf("listening on http://%s/mcp; starting initial sync", srv.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}
