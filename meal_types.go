package main

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type typeOptions struct {
	Color  *string `json:"color,omitempty" jsonschema:"Hex color #RRGGBB"`
	AllDay *bool   `json:"export_all_day,omitempty"`
	Time   *string `json:"export_time,omitempty" jsonschema:"Local HH:MM (24-hour clock)"`
}

type newType struct {
	Name string `json:"name"`
	typeOptions
}

type updateType struct {
	UID  string  `json:"uid"`
	Name *string `json:"name,omitempty"`
	typeOptions
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func (s *snapshot) saveType(r record, name *string, in typeOptions) (changes, error) {
	if name == nil && in == (typeOptions{}) {
		return changes{}, errors.New("specify at least one meal type change")
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" {
			return changes{}, errors.New("meal type name cannot be blank")
		}
		for _, t := range s.MealTypes {
			if t["deleted"] != true && t["uid"] != r["uid"] && strings.EqualFold(n, t.str("name")) {
				return changes{}, errors.New("meal type name already exists")
			}
		}
		r["name"] = n
	}
	if in.Color != nil {
		if !hexColor.MatchString(*in.Color) {
			return changes{}, errors.New("expected #RRGGBB color")
		}
		r["color"] = strings.ToUpper(*in.Color)
	}
	if in.AllDay != nil {
		r["export_all_day"] = *in.AllDay
	}
	if in.Time != nil {
		t, err := time.Parse("15:04", *in.Time)
		if err != nil {
			return changes{}, errors.New("expected HH:MM export time")
		}
		r["export_time"] = t.Hour()*3600 + t.Minute()*60
	}
	return single("mealtypes", r), nil
}

func customType(t record) bool {
	// Standard types have original_type 0–3 and fixed 64-character UIDs.
	// Cloud normalizes a custom type's null original_type to zero.
	return t["original_type"] == nil || numericValue(t["original_type"]) == 0 && len(t.str("uid")) == 36
}

func (s *snapshot) deleteType(in uidInput) (changes, error) {
	t := byID(s.MealTypes, in.UID)
	if t == nil || !customType(t) {
		return changes{}, errors.New("unknown or built-in meal type")
	}
	for _, items := range [][]record{s.Meals, s.MenuItems} {
		for _, m := range items {
			if m["deleted"] != true && s.typeFor(m).str("uid") == in.UID {
				return changes{}, errors.New("meal type is still used by a meal or menu item")
			}
		}
	}
	return single("mealtypes", tombstone(t)), nil
}

func mealTypeTools(server *mcp.Server, l *library) {
	tool(server, l, "list_meal_types", "List meal types in display order with color, custom flag and export time in seconds since local midnight.", true, func(_ context.Context, s *snapshot, _ struct{}) (record, error) {
		rows := sortedRows(s.MealTypes)
		for i, r := range rows {
			rows[i] = maps.Clone(r)
			rows[i]["custom"] = customType(r)
		}
		return record{"meal_types": rows}, nil
	})
	editTool(server, l, "create_meal_type", "Create a custom meal type. Defaults to all-day unless export_time is set.", func(s *snapshot, in newType) (changes, error) {
		r := record{"uid": newUID(), "original_type": 0, "color": "#2161C9", "export_all_day": in.Time == nil, "export_time": 0, "order_flag": nextOrder(s.MealTypes)}
		return s.saveType(r, &in.Name, in.typeOptions)
	})
	editTool(server, l, "update_meal_type", "Edit meal type name, color, all-day status or calendar time.", func(s *snapshot, in updateType) (changes, error) {
		r := byID(s.MealTypes, in.UID)
		if r == nil {
			return changes{}, errors.New("meal type not found")
		}
		return s.saveType(maps.Clone(r), in.Name, in.typeOptions)
	})
	editTool(server, l, "delete_meal_type", "Remove an unused custom type. Built-in and referenced types are protected.", (*snapshot).deleteType)
	editTool(server, l, "reorder_meal_types", "Set the display order of all meal types.", func(s *snapshot, in ordering) (changes, error) {
		return reorder("mealtypes", selectRows(s.MealTypes, nil), in)
	})
}
