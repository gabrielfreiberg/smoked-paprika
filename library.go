package main

import (
	"context"
	"errors"
	"log"
	"maps"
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
	Meals      int64 `json:"meals"`
	MealTypes  int64 `json:"mealtypes"`
	Menus      int64 `json:"menus"`
	MenuItems  int64 `json:"menuitems"`
}

type planner struct {
	Meals     []record `json:"meals"`
	MealTypes []record `json:"mealtypes"`
	Menus     []record `json:"menus"`
	MenuItems []record `json:"menuitems"`
}

type snapshot struct {
	planner
	version                        revision
	recipes                        map[string]record
	categories, photos             []record
	cookbooks, membership          []record
	index, byRating, recent, trash []*entry
	byRecipe                       map[string]*entry
	schedule                       []record
}

type library struct {
	cloud      *cloud
	dir        string
	cacheDir   string
	current    atomic.Pointer[snapshot]
	writer     sync.Mutex
	backupMu   sync.Mutex
	lastBackup *backupJob
	zone       *time.Location
	weekStart  time.Weekday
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
	return l.refreshLocked(ctx, force)
}

func (l *library) refreshLocked(ctx context.Context, force bool) error {
	old := l.current.Load()
	s := &snapshot{}
	if err := l.cloud.get(ctx, "status", &s.version); err != nil {
		return err
	}
	if !force && old != nil && old.version == s.version {
		return nil
	}
	// Planner and category edits are frequent and have independent revision
	// counters. Reuse the immutable recipe data when its sources didn't change.
	if !force && old != nil && old.version.Recipes == s.version.Recipes && old.version.Cookbooks == s.version.Cookbooks && old.version.Photos == s.version.Photos {
		next := *old
		next.version = s.version
		for _, c := range []struct {
			path          string
			before, after int64
		}{
			{"categories", old.version.Categories, s.version.Categories},
			{"mealtypes", old.version.MealTypes, s.version.MealTypes},
			{"meals", old.version.Meals, s.version.Meals},
			{"menus", old.version.Menus, s.version.Menus},
			{"menuitems", old.version.MenuItems, s.version.MenuItems},
		} {
			if c.before == c.after {
				continue
			}
			var fresh []record // never decode into a shared slice
			if err := l.cloud.get(ctx, c.path, &fresh); err != nil {
				return err
			}
			*next.collection(c.path) = fresh
		}
		if err := l.checkVersion(ctx, &next); err != nil {
			return err
		}
		next.buildIndex()
		l.current.Store(&next)
		return nil
	}
	var refs []record
	if err := l.cloud.get(ctx, "recipes", &refs); err != nil {
		return err
	}
	if err := l.cloud.get(ctx, "categories", &s.categories); err != nil {
		return err
	}
	if err := l.cloud.get(ctx, "cookbooks", &s.cookbooks); err != nil {
		return err
	}
	if err := l.cloud.get(ctx, "recipes/cookbooks", &s.membership); err != nil {
		return err
	}
	if err := l.cloud.get(ctx, "photos", &s.photos); err != nil {
		return err
	}
	for _, path := range []string{"mealtypes", "meals", "menus", "menuitems"} {
		if err := l.cloud.get(ctx, path, s.collection(path)); err != nil {
			return err
		}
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
	log.Printf("sync complete: %d recipes, %d in trash, %d photos", len(s.recipes), len(s.trash), len(s.photos))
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
