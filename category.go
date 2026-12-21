package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

type createCategoryInput struct {
	Name      string `json:"name"`
	ParentUID string `json:"parent_uid,omitempty" jsonschema:"Existing parent category UID; omit for a root category"`
}

type renameCategoryInput struct {
	UID  string `json:"uid" jsonschema:"Existing category UID from list_categories"`
	Name string `json:"name" jsonschema:"New category name"`
}

func categoryByID(categories []record, id string) record {
	for _, c := range categories {
		if c.str("uid") == id && c["deleted"] != true {
			return c
		}
	}
	return nil
}

// An empty uid is reserved for creation. The rename tool validates its
// required UID before entering this shared path.
func (l *library) saveCategory(ctx context.Context, uid, name, parent string) (record, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("category name cannot be blank")
	}
	l.writer.Lock()
	defer l.writer.Unlock()
	s, err := l.load()
	if err != nil {
		return nil, err
	}
	var categories []record
	if err := l.cloud.get(ctx, "categories", &categories); err != nil {
		return nil, err
	}
	var changed record
	if uid != "" {
		changed = maps.Clone(categoryByID(categories, uid))
		if changed == nil {
			return nil, errors.New("category UID not found")
		}
	} else {
		uid = strings.ToUpper(uuid.NewString())
		changed = record{"uid": uid, "parent_uid": nil, "cookbook_uid": nil}
		if parent != "" {
			p := categoryByID(categories, parent)
			if p == nil {
				return nil, errors.New("parent category UID not found")
			}
			changed["parent_uid"], changed["cookbook_uid"] = parent, p["cookbook_uid"]
		}
		order := 0
		for _, c := range categories {
			if c.str("parent_uid") == parent && c.str("cookbook_uid") == changed.str("cookbook_uid") {
				order = max(order, numericValue(c["order_flag"])+1)
			}
		}
		changed["order_flag"] = order
	}
	changed["name"] = name
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	saveErr := l.cloud.upload(commit, "categories", []record{changed}, "", nil)
	var after []record
	readErr := l.cloud.get(commit, "categories", &after)
	actual := categoryByID(after, uid)
	if readErr != nil || actual == nil || actual.str("name") != name ||
		actual.str("parent_uid") != changed.str("parent_uid") || actual.str("cookbook_uid") != changed.str("cookbook_uid") {
		return nil, fmt.Errorf("could not confirm category %s; check Paprika before retrying: %w", uid,
			errors.Join(saveErr, readErr, errors.New("category read-back mismatch")))
	}
	notifyErr := l.cloud.notify(commit)
	next := *s
	next.categories = after
	next.buildIndex()
	l.current.Store(&next)
	return writeResult(record{"category": actual, "uid": uid, "name": name}, notifyErr), nil
}
