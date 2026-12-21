package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

type asset struct {
	Kind     string `json:"kind"`
	ID       string `json:"uid"`
	File     string `json:"file"`
	SHA256   string `json:"sha256"`
	signed   string
	expected string
}

type archive struct {
	planner
	Format     int       `json:"format"`
	Created    time.Time `json:"created"`
	Revision   revision  `json:"revision"`
	Recipes    []record  `json:"recipes"`
	Categories []record  `json:"categories"`
	Photos     []record  `json:"photos"`
	Cookbooks  []record  `json:"cookbooks"`
	Membership []record  `json:"recipe_cookbooks"`
	Assets     []asset   `json:"assets"`
}

func writeJSON(path string, v any) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(v)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (c *cloud) download(ctx context.Context, a asset) ([]byte, error) {
	if a.signed != "" {
		// Cached main-image links expire independently of recipe revisions.
		if data, err := c.image(ctx, a.signed); err == nil {
			return data, nil
		}
	}
	if !validID(a.ID) {
		return nil, errors.New("invalid image reference")
	}
	var info record
	if err := c.get(ctx, a.Kind+"/"+a.ID, &info); err != nil {
		return nil, err
	}
	return c.image(ctx, info.str("photo_url"))
}

// Paprika can serve a zero-length object even when a synced device holds
// the original. Accept cached bytes only if they match the cloud checksum.
func (l *library) image(ctx context.Context, src asset) ([]byte, string, error) {
	want := strings.ToLower(src.expected)
	var path string
	if raw, err := hex.DecodeString(want); err == nil && len(raw) == sha256.Size && l.cacheDir != "" {
		path = filepath.Join(l.cacheDir, "images", want)
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 && fmt.Sprintf("%x", sha256.Sum256(data)) == want {
			return data, want, nil
		}
	}
	data, err := l.cloud.download(ctx, src)
	if err != nil {
		return nil, "", fmt.Errorf("%s image %s: %w", src.Kind, src.ID, err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if want != "" && want != digest {
		return nil, "", fmt.Errorf("photo checksum mismatch for %s %s", src.Kind, src.ID)
	}
	if path != "" {
		// Cache writes are optional; the exported copy below is mandatory.
		if f, err := os.CreateTemp(filepath.Dir(path), ".image-"); err == nil {
			defer os.Remove(f.Name())
			_, writeErr := f.Write(data)
			if closeErr := f.Close(); writeErr == nil && closeErr == nil {
				_ = os.Rename(f.Name(), path)
			}
		}
	}
	return data, digest, nil
}

type backupInput struct {
	StatusOnly bool `json:"status_only,omitempty" jsonschema:"Check the last backup without starting a new one"`
}

type backupJob struct {
	done   chan struct{}
	result record
	err    error
}

// Some clients time out tools/call in 60 seconds. Finish a long download
// independently and let the same tool report its outcome without restarting.
func (l *library) backupTool(ctx context.Context, statusOnly bool) (record, error) {
	l.backupMu.Lock()
	job := l.lastBackup
	running := record{"status": "running", "message": "Backup not yet complete. Call backup_recipes with status_only=true to check it."}
	if job != nil {
		select {
		case <-job.done:
		default:
			l.backupMu.Unlock()
			return running, nil
		}
	}
	if statusOnly {
		l.backupMu.Unlock()
		if job == nil {
			return record{"status": "no backup since service start"}, nil
		}
		return job.result, job.err
	}
	job = &backupJob{done: make(chan struct{})}
	l.lastBackup = job
	l.backupMu.Unlock()
	go func() {
		defer close(job.done)
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Hour)
		defer cancel()
		job.result, job.err = l.backup(work)
		if job.err != nil {
			log.Printf("backup failed: %v", job.err)
			return
		}
		job.result["status"] = "complete"
		log.Printf("backup complete: %d recipes, %d image files", job.result["recipes"], job.result["image_files"])
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-job.done:
		return job.result, job.err
	case <-time.After(30 * time.Second):
		return running, nil
	}
}

func (l *library) backup(ctx context.Context) (record, error) {
	if err := l.refresh(ctx, true); err != nil {
		return nil, err
	}
	s := l.current.Load()
	a := archive{Format: 2, planner: s.planner, Created: time.Now().UTC(), Revision: s.version, Categories: s.categories, Photos: s.photos, Recipes: []record{}, Assets: []asset{}}
	a.Cookbooks, a.Membership = s.cookbooks, s.membership
	for id, r := range s.recipes {
		a.Recipes = append(a.Recipes, publicRecipe(r))
		if r.str("photo") != "" || r.str("photo_url") != "" || r.str("photo_hash") != "" {
			a.Assets = append(a.Assets, asset{Kind: "recipe", ID: id, signed: r.str("photo_url"), expected: r.str("photo_hash")})
		}
	}
	for _, p := range s.photos {
		a.Assets = append(a.Assets, asset{Kind: "photo", ID: p.str("uid"), expected: p.str("hash")})
	}

	if err := os.MkdirAll(l.dir, 0700); err != nil {
		return nil, err
	}
	if l.cacheDir != "" {
		if err := os.MkdirAll(filepath.Join(l.cacheDir, "images"), 0700); err != nil {
			return nil, err
		}
	}
	tmp, err := os.MkdirTemp(l.dir, ".incomplete-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err = os.Mkdir(filepath.Join(tmp, "images"), 0700); err != nil {
		return nil, err
	}
	// Multiple records often refer to exactly the same original image.
	// Keep every reference but only store the bytes once per snapshot.
	byHash := map[string][]int{}
	for i, v := range a.Assets {
		key := strings.ToLower(v.expected)
		if key == "" {
			key = fmt.Sprintf("unknown-%d", i)
		}
		byHash[key] = append(byHash[key], i)
	}
	g, work := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for _, refs := range byHash {
		if work.Err() != nil {
			break
		}
		g.Go(func() error {
			src := a.Assets[refs[0]]
			data, digest, err := l.image(work, src)
			if err != nil {
				return err
			}
			file := fmt.Sprintf("images/%06d.json", refs[0])
			if err := writeJSON(filepath.Join(tmp, file), record{"media_type": http.DetectContentType(data), "data": data}); err != nil {
				return err
			}
			for _, idx := range refs {
				a.Assets[idx].File = file
				a.Assets[idx].SHA256 = digest
			}
			return nil
		})
	}
	if err = g.Wait(); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = l.checkVersion(ctx, s); err != nil {
		return nil, err
	}
	if err = writeJSON(filepath.Join(tmp, "library.json"), a); err != nil {
		return nil, err
	}
	dest := filepath.Join(l.dir, "paprika-"+a.Created.Format("20060102T150405.000000000Z"))
	if err = os.Rename(tmp, dest); err != nil {
		return nil, err
	}
	return record{"directory": dest, "recipes": len(a.Recipes), "photos": len(a.Photos), "image_references": len(a.Assets), "image_files": len(byHash),
		"meals": len(a.Meals), "mealtypes": len(a.MealTypes), "menus": len(a.Menus), "menuitems": len(a.MenuItems)}, nil
}
