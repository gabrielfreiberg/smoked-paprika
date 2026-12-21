package main

import (
	"context"
	"errors"
	"log"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

type revision struct {
	Recipes    int64 `json:"recipes"`
	Photos     int64 `json:"photos"`
	Categories int64 `json:"categories"`
	Cookbooks  int64 `json:"cookbooks"`
}

type entry struct {
	id, name, ingredients string
	categories            []string
}

type snapshot struct {
	version            revision
	recipes            map[string]record
	categories, photos []record
	index              []entry
}

// Only called before publication. Published records (including nested slices)
// are immutable; readers never contend with cloud downloads.
func (s *snapshot) buildIndex() {
	s.index = make([]entry, 0, len(s.recipes))
	for id, r := range s.recipes {
		if r["in_trash"] == true || r["deleted"] == true {
			continue
		}
		e := entry{id: id, name: strings.ToLower(r.str("name")), ingredients: strings.ToLower(r.str("ingredients"))}
		cats, _ := r["categories"].([]any)
		for _, v := range cats {
			if uid, ok := v.(string); ok {
				e.categories = append(e.categories, uid)
			}
		}
		s.index = append(s.index, e)
	}
	sort.Slice(s.index, func(i, j int) bool {
		a, b := s.index[i], s.index[j]
		if a.name == b.name {
			return a.id < b.id
		}
		return a.name < b.name
	})
}

type library struct {
	cloud      *cloud
	dir        string
	cacheDir   string
	current    atomic.Pointer[snapshot]
	writer     sync.Mutex
	backupMu   sync.Mutex
	lastBackup *backupJob
}

func (l *library) load() (*snapshot, error) {
	s := l.current.Load()
	if s == nil {
		return nil, errors.New("Paprika is still loading the first complete sync; retry shortly (check service logs if this persists)")
	}
	return s, nil
}

func (l *library) run(ctx context.Context, interval time.Duration) {
	for {
		delay := interval
		if err := l.refresh(ctx, false); err != nil {
			log.Printf("sync: %v", err)
			if l.current.Load() == nil {
				delay = min(interval, 15*time.Second)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (l *library) refresh(ctx context.Context, force bool) error {
	l.writer.Lock()
	defer l.writer.Unlock()
	old := l.current.Load()
	s := &snapshot{}
	if err := l.cloud.get(ctx, "status", &s.version); err != nil {
		return err
	}
	if !force && old != nil && old.version == s.version {
		return nil
	}
	var refs []record
	if err := l.cloud.get(ctx, "recipes", &refs); err != nil {
		return err
	}
	if err := l.cloud.get(ctx, "categories", &s.categories); err != nil {
		return err
	}
	if err := l.cloud.get(ctx, "photos", &s.photos); err != nil {
		return err
	}
	s.recipes = make(map[string]record, len(refs))
	for _, ref := range refs {
		id := ref.str("uid")
		_, duplicate := s.recipes[id]
		if !validID(id) || ref.str("hash") == "" || duplicate {
			return errors.New("invalid recipe index")
		}
		s.recipes[id] = nil
	}
	var mu sync.Mutex
	loaded := 0
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(2)
	for _, ref := range refs {
		if work.Err() != nil {
			break
		}
		group.Go(func() error {
			id := ref.str("uid")
			var r record
			if old != nil {
				r = old.recipes[id]
			}
			if r.str("hash") != ref.str("hash") {
				r = l.cachedRecipe(id, ref.str("hash"))
			}
			if r.str("hash") != ref.str("hash") {
				var err error
				r, err = l.cloud.recipe(work, id)
				if err != nil {
					return err
				}
				if r.str("hash") != ref.str("hash") {
					return errors.New("recipe changed during sync")
				}
				l.cacheRecipe(r)
			}
			mu.Lock()
			s.recipes[id] = r
			loaded++
			if old == nil && loaded%100 == 0 {
				log.Printf("loading: %d/%d recipes", loaded, len(refs))
			}
			mu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := l.checkVersion(ctx, s); err != nil {
		return err
	}
	s.buildIndex()
	l.current.Store(s)
	log.Printf("sync complete: %d recipes, %d in trash, %d photos", len(s.recipes), len(s.recipes)-len(s.index), len(s.photos))
	return nil
}

func (l *library) checkVersion(ctx context.Context, s *snapshot) error {
	var v revision
	if err := l.cloud.get(ctx, "status", &v); err != nil {
		return err
	}
	if v != s.version {
		return errors.New("library changed during operation; retry")
	}
	return nil
}

func publicRecipe(r record) record {
	out := maps.Clone(r)
	delete(out, "photo_url") // transient signed credential
	return out
}

type filter struct {
	Query      string `json:"query,omitempty" jsonschema:"Text in name OR ingredients"`
	Name       string `json:"name,omitempty" jsonschema:"Substring of the recipe name"`
	Ingredient string `json:"ingredient,omitempty" jsonschema:"Substring of the ingredients"`
	Category   string `json:"category,omitempty" jsonschema:"Exact category name or UID"`
	Limit      int    `json:"limit,omitempty" jsonschema:"Maximum results (default 10, maximum 50)"`
}

type page struct {
	Category string `json:"category,omitempty" jsonschema:"Exact category name or UID"`
	Offset   int    `json:"offset,omitempty" jsonschema:"Zero-based starting offset"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Maximum results (default 25, maximum 100)"`
}

func (s *snapshot) list(f filter, offset int) (record, error) {
	if offset < 0 || f.Limit < 1 || f.Limit > 100 {
		return nil, errors.New("offset must be nonnegative and limit must be 1–100")
	}
	lower := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	q, name, ingredient := lower(f.Query), lower(f.Name), lower(f.Ingredient)
	cat := strings.TrimSpace(f.Category)
	categories := map[string]string{}
	matches := map[string]bool{}
	for _, c := range s.categories {
		uid := c.str("uid")
		categories[uid] = c.str("name")
		if strings.EqualFold(cat, uid) || strings.EqualFold(cat, c.str("name")) {
			matches[uid] = true
		}
	}
	results := []record{}
	total := 0
	for _, e := range s.index {
		if !strings.Contains(e.name, name) || !strings.Contains(e.ingredients, ingredient) ||
			(!strings.Contains(e.name, q) && !strings.Contains(e.ingredients, q)) {
			continue
		}
		ok := cat == ""
		names := []string{}
		for _, id := range e.categories {
			ok = ok || matches[id]
			if n := categories[id]; n != "" {
				names = append(names, n)
			}
		}
		if !ok {
			continue
		}
		if total >= offset && len(results) < f.Limit {
			r := s.recipes[e.id]
			results = append(results, record{"id": e.id, "name": r["name"], "categories": names, "rating": r["rating"]})
		}
		total++
	}
	out := record{"recipes": results, "total": total, "offset": offset}
	if offset+len(results) < total {
		out["next_offset"] = offset + len(results)
	}
	return out, nil
}

func (s *snapshot) full(id string) (record, error) {
	r, ok := s.recipes[id]
	if !ok {
		return nil, errors.New("recipe ID not found")
	}
	out := publicRecipe(r)
	photos := []record{}
	for _, p := range s.photos {
		if p.str("recipe_uid") == id {
			photos = append(photos, p)
		}
	}
	out["photos"] = photos
	return out, nil
}
