package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func editTool[I any](server *mcp.Server, l *library, name, description string, plan func(*snapshot, I) (changes, error)) {
	tool(server, l, name, description, false, func(ctx context.Context, _ *snapshot, in I) (record, error) {
		return l.change(ctx, func(s *snapshot) (changes, error) { return plan(s, in) })
	})
}

func (s *snapshot) collection(path string) *[]record {
	switch path {
	case "categories":
		return &s.categories
	case "meals":
		return &s.Meals
	case "mealtypes":
		return &s.MealTypes
	case "menus":
		return &s.Menus
	case "menuitems":
		return &s.MenuItems
	default:
		panic("unknown sync collection")
	}
}

func byID(rows []record, id string) record {
	for _, r := range rows {
		if id != "" && r.str("uid") == id && r["deleted"] != true {
			return r
		}
	}
	return nil
}

func selectRows(rows []record, match func(record) bool) []record {
	out := []record{}
	for _, r := range rows {
		if r["deleted"] != true && (match == nil || match(r)) {
			out = append(out, r)
		}
	}
	return out
}

func order(a, b record) int {
	return cmp.Or(cmp.Compare(numericValue(a["order_flag"]), numericValue(b["order_flag"])), cmp.Compare(a.str("uid"), b.str("uid")))
}

func nextOrder(rows []record) int {
	n := 0
	for _, r := range rows {
		if r["deleted"] != true {
			n = max(n, numericValue(r["order_flag"])+1)
		}
	}
	return n
}

func newUID() string { return strings.ToUpper(uuid.NewString()) }

func tombstone(r record) record { return record{"uid": r["uid"], "deleted": true} }

type uidInput struct {
	UID string `json:"uid"`
}

type ordering struct {
	UIDs    []string `json:"uids" jsonschema:"All UIDs in this group exactly once in the desired order"`
	Preview bool     `json:"preview,omitempty"`
}

func reorder(path string, group []record, in ordering) (changes, error) {
	if len(group) == 0 || len(group) != len(in.UIDs) {
		return changes{}, errors.New("provide every UID in the group exactly once")
	}
	seen := map[string]bool{}
	var rows []record
	for i, id := range in.UIDs {
		r := byID(group, id)
		if r == nil || seen[id] {
			return changes{}, errors.New("unknown or duplicate UID in ordering")
		}
		seen[id] = true
		if numericValue(r["order_flag"]) != i {
			c := maps.Clone(r)
			c["order_flag"] = i
			rows = append(rows, c)
		}
	}
	return batch(path, rows, record{"uids": in.UIDs, "changed": len(rows)}, in.Preview), nil
}

type upload struct {
	path string
	rows []record
}

type changes struct {
	uploads []upload
	result  record
	preview bool
}

func batch(path string, rows []record, result record, preview bool) changes {
	return changes{[]upload{{path, rows}}, result, preview}
}

func single(path string, r record) changes {
	return batch(path, []record{r}, record{"uid": r["uid"], "record": r}, false)
}

// Plan under the same lock as sync. A fresh status check refreshes all
// dependencies if another device has edited any collection.
func (l *library) change(ctx context.Context, plan func(*snapshot) (changes, error)) (record, error) {
	l.writer.Lock()
	defer l.writer.Unlock()
	if err := l.refreshLocked(ctx, false); err != nil {
		return nil, err
	}
	s := l.current.Load()
	ch, err := plan(s)
	if err != nil {
		return nil, err
	}
	return l.commitChanges(ctx, s, ch)
}

func confirmed(rows []record, want record) bool {
	actual := byID(rows, want.str("uid"))
	if want["deleted"] == true {
		return actual == nil
	}
	if actual == nil {
		return false
	}
	// Compare through JSON so json.Number and locally generated ints agree.
	for k, v := range want {
		left, _ := json.Marshal(v)
		right, _ := json.Marshal(actual[k])
		if !bytes.Equal(left, right) {
			return false
		}
	}
	return true
}

func (l *library) confirmCollection(ctx context.Context, next *snapshot, u upload) error {
	var after []record
	if err := l.cloud.get(ctx, u.path, &after); err != nil {
		return err
	}
	for _, r := range u.rows {
		if !confirmed(after, r) {
			return fmt.Errorf("%s %s read-back mismatch", u.path, r.str("uid"))
		}
	}
	*next.collection(u.path) = after
	return nil
}

// The caller holds writer. Never retry a POST on ambiguous failure. In a
// multi-collection write confirm the parent (or child removals) first.
func (l *library) commitChanges(ctx context.Context, s *snapshot, ch changes) (record, error) {
	for _, u := range ch.uploads {
		if len(u.rows) > 500 {
			return nil, errors.New("at most 500 records per collection per write")
		}
	}
	if ch.preview {
		ch.result["preview"] = true
		return ch.result, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	next := *s
	saved := 0
	for _, u := range ch.uploads {
		if len(u.rows) == 0 {
			continue
		}
		saveErr := l.cloud.upload(work, u.path, u.rows, "", nil)
		if readErr := l.confirmCollection(work, &next, u); readErr != nil {
			if saved > 0 {
				_ = l.cloud.notify(work)
			}
			return nil, fmt.Errorf("could not confirm %s; some changes may have been saved; check Paprika before retrying: %w", u.path, errors.Join(saveErr, readErr))
		}
		saved++
	}
	if saved == 0 {
		return ch.result, nil
	}
	notifyErr := l.cloud.notify(work)
	// A menu and its items sync independently. An initial item read-back can
	// succeed even if items disappear while another client syncs the parent.
	if saved > 1 {
		for _, u := range ch.uploads {
			if err := l.confirmCollection(work, &next, u); err != nil {
				return nil, fmt.Errorf("could not verify menu %s after notification; check Cloud before retrying: %w", ch.result.str("uid"), err)
			}
		}
	}
	next.buildIndex()
	l.current.Store(&next)
	return writeResult(ch.result, notifyErr), nil
}

func sortedRows(rows []record) []record {
	out := selectRows(rows, nil)
	slices.SortFunc(out, order)
	return out
}
