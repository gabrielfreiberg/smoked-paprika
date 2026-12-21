package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Pointers distinguish omitted values from explicit "", 0, false and [].
type Fields struct {
	Description     *string   `json:"description,omitempty"`
	Ingredients     *string   `json:"ingredients,omitempty" jsonschema:"One ingredient per line"`
	Directions      *string   `json:"directions,omitempty"`
	Notes           *string   `json:"notes,omitempty"`
	NutritionalInfo *string   `json:"nutritional_info,omitempty"`
	Servings        *string   `json:"servings,omitempty"`
	Difficulty      *string   `json:"difficulty,omitempty"`
	PrepTime        *string   `json:"prep_time,omitempty"`
	CookTime        *string   `json:"cook_time,omitempty"`
	TotalTime       *string   `json:"total_time,omitempty"`
	Source          *string   `json:"source,omitempty"`
	SourceURL       *string   `json:"source_url,omitempty"`
	Rating          *int      `json:"rating,omitempty" jsonschema:"0 to 5 stars"`
	Favorite        *bool     `json:"on_favorites,omitempty"`
	Pinned          *bool     `json:"is_pinned,omitempty"`
	Categories      *[]string `json:"categories,omitempty" jsonschema:"Replacement list of existing category UIDs; [] clears it"`
}

type createInput struct {
	Name string `json:"name"`
	Fields
}

type updateInput struct {
	ID   string  `json:"id"`
	Name *string `json:"name,omitempty"`
	Fields
}

type recipeID struct {
	ID string `json:"id" jsonschema:"Paprika recipe UID from search_recipes, list_recipes or list_trash"`
}

func newRecipe() record {
	r := record{
		"uid":        strings.ToUpper(uuid.NewString()),
		"created":    time.Now().UTC().Format("2006-01-02 15:04:05"),
		"categories": []any{}, "rating": 0, "in_trash": false, "is_pinned": false,
		"on_favorites": false, "on_grocery_list": false,
		"photo": nil, "photo_hash": nil, "photo_large": nil, "scale": nil,
		"image_url": nil, "nutrition": nil, "cookbook_uid": nil, "metadata_version": nil,
		"servings_min": nil, "servings_max": nil, "prep_minutes": nil, "cook_minutes": nil, "total_minutes": nil,
	}
	for _, k := range []string{"ingredients", "directions", "notes", "description", "nutritional_info", "servings", "difficulty", "source", "source_url", "prep_time", "cook_time", "total_time"} {
		r[k] = ""
	}
	return r
}

func (s *snapshot) apply(r record, name *string, f Fields) error {
	if name != nil {
		if strings.TrimSpace(*name) == "" {
			return errors.New("name cannot be blank")
		}
		r["name"] = *name
	}
	if f.Rating != nil && (*f.Rating < 0 || *f.Rating > 5) {
		return errors.New("rating must be 0–5")
	}
	if f.Categories != nil {
		valid := map[string]bool{}
		for _, c := range s.categories {
			valid[c.str("uid")] = c["deleted"] != true
		}
		for _, id := range *f.Categories {
			if !valid[id] {
				return errors.New("unknown or duplicate category UID; see list_categories")
			}
			delete(valid, id)
		}
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if name == nil && string(data) == "{}" {
		return errors.New("supply at least one field to update")
	}
	if err = json.Unmarshal(data, &r); err != nil {
		return err
	}
	// Let Paprika recalculate derived values instead of keeping stale ranges.
	for k, v := range map[string]*string{"prep_minutes": f.PrepTime, "cook_minutes": f.CookTime, "total_minutes": f.TotalTime} {
		if v != nil {
			r[k] = nil
			r["metadata_version"] = nil
		}
	}
	if f.Servings != nil {
		r["servings_min"] = nil
		r["servings_max"] = nil
		r["metadata_version"] = nil
	}
	return nil
}

type recipeAction int

const (
	createRecipe recipeAction = iota
	updateRecipe
	trashRecipe
	restoreRecipe
	setPhoto
)

type recipeEdit struct {
	action     recipeAction
	id         string
	name       *string
	fields     Fields
	photo      []byte
	assignment *assignment
}

func (l *library) write(ctx context.Context, edit recipeEdit) (record, error) {
	l.writer.Lock()
	defer l.writer.Unlock()
	if edit.assignment != nil || edit.fields.Categories != nil {
		if err := l.refreshLocked(ctx, false); err != nil {
			return nil, err
		}
	}
	s, err := l.load()
	if err != nil {
		return nil, err
	}
	id := edit.id
	var r record
	if edit.action == createRecipe {
		r = newRecipe()
		id = r.str("uid")
	} else {
		if s.recipes[id] == nil {
			return nil, errors.New("recipe ID not found")
		}
		fresh, err := l.cloud.recipe(ctx, id)
		if err != nil {
			return nil, err
		}
		if fresh["deleted"] == true {
			return nil, errors.New("recipe permanently deleted")
		}
		if edit.action == restoreRecipe && fresh["in_trash"] != true {
			return nil, errors.New("recipe is not in Trash")
		}
		if edit.action != restoreRecipe && fresh["in_trash"] == true {
			return nil, errors.New("recipe already trashed or deleted")
		}
		r = publicRecipe(fresh)
	}
	switch edit.action {
	case trashRecipe, restoreRecipe:
		r["in_trash"] = edit.action == trashRecipe
	case setPhoto:
		r["photo"] = strings.ToUpper(uuid.NewString()) + ".jpg"
		r["photo_hash"] = fmt.Sprintf("%X", sha256.Sum256(edit.photo))
		r["photo_large"] = nil // no longer the thumbnail of an old gallery photo
	case createRecipe, updateRecipe:
		if edit.assignment != nil {
			ids, err := s.assigned(r, *edit.assignment)
			if err != nil {
				return nil, err
			}
			edit.fields.Categories = &ids
		}
		if err = s.apply(r, edit.name, edit.fields); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unknown recipe operation")
	}
	var nonce [8]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	r["hash"] = fmt.Sprintf("%X", nonce)
	delete(r, "deleted")

	// Finish verification and notification even if a phone disconnects mid-write.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	saveErr := l.cloud.upload(commit, "recipe/"+id, r, r.str("photo"), edit.photo)
	actual, readErr := l.cloud.recipe(commit, id)
	confirmed := readErr == nil && actual.str("hash") == r.str("hash") && actual["deleted"] != true && actual["in_trash"] == (edit.action == trashRecipe)
	if edit.action == setPhoto {
		confirmed = confirmed && actual.str("photo") == r.str("photo") && actual.str("photo_hash") == r.str("photo_hash")
	}
	if saveErr != nil && !confirmed {
		return nil, fmt.Errorf("could not confirm write for %s: %w; check Paprika before retrying", id, saveErr)
	}
	if !confirmed {
		return nil, fmt.Errorf("Paprika accepted the request for %s but read-back did not confirm it; check before retrying", id)
	}
	notifyErr := l.cloud.notify(commit)
	next := *s
	l.cacheRecipe(actual)
	next.recipes = maps.Clone(s.recipes)
	next.recipes[id] = actual
	next.buildIndex()
	l.current.Store(&next)
	out := record{"id": id, "name": actual["name"], "in_trash": actual["in_trash"]}
	if edit.action == setPhoto {
		out["photo_hash"] = actual.str("photo_hash")
	}
	return writeResult(out, notifyErr), nil
}

func writeResult(out record, notifyErr error) record {
	out["notified"] = notifyErr == nil
	if notifyErr != nil {
		out["warning"] = "Saved, but sync notification failed. Use Sync Now on other devices."
		log.Printf("notify after save: %v", notifyErr)
	}
	return out
}
