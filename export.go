package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

type exportInput struct {
	planView
	Format string `json:"format" jsonschema:"markdown or ical"`
}

var escapeCalendar = strings.NewReplacer("\\", "\\\\", "\r\n", `\n`, "\n", `\n`, "\r", `\n`, ";", `\;`, ",", `\,`)

// RFC 5545 lines are folded at 75 octets, never inside a UTF-8 rune.
func calendarLine(b *strings.Builder, line string) {
	width := 0
	for _, r := range line {
		n := utf8.RuneLen(r)
		if width+n > 75 {
			b.WriteString("\r\n ")
			width = 1
		}
		b.WriteRune(r)
		width += n
	}
	b.WriteString("\r\n")
}

func (l *library) export(_ context.Context, s *snapshot, in exportInput) (record, error) {
	period, err := l.period(in.planView)
	if err != nil {
		return nil, err
	}
	meals, err := s.rangeMeals(period, in.MealType)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	const stamp = "20060102T150405Z"
	now := time.Now().UTC().Format(stamp)
	switch in.Format {
	case "markdown":
		fmt.Fprintf(&b, "# Meal plan: %s – %s\n", period.Start, period.End)
	case "ical":
		b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Smoked Paprika//Meal Plan//EN\r\n")
	default:
		return nil, errors.New("format must be markdown or ical")
	}
	last := ""
	for _, m := range meals {
		t := s.typeFor(m)
		d, err := parseDay(mealDate(m))
		if err != nil {
			return nil, err
		}
		title := cmp.Or(t.str("name"), "Meal") + ": " + m.str("name")
		if scale := m.str("scale"); scale != "" && scale != "1/1" {
			title += " (" + scale + "×)"
		}
		if in.Format == "markdown" {
			if day(d) != last {
				last = day(d)
				fmt.Fprintf(&b, "\n## %s\n", last)
			}
			fmt.Fprintf(&b, "- %s\n", strings.Join(strings.Fields(title), " "))
			continue
		}
		calendarLine(&b, "BEGIN:VEVENT")
		calendarLine(&b, "UID:"+escapeCalendar.Replace(m.str("uid"))+"@smoked-paprika")
		calendarLine(&b, "DTSTAMP:"+now)
		sec := numericValue(t["export_time"])
		if t["export_all_day"] == true || sec < 0 || sec >= 86400 {
			calendarLine(&b, "DTSTART;VALUE=DATE:"+d.Format("20060102"))
		} else {
			local := time.Date(d.Year(), d.Month(), d.Day(), sec/3600, (sec/60)%60, sec%60, 0, l.location())
			calendarLine(&b, "DTSTART:"+local.UTC().Format(stamp))
		}
		calendarLine(&b, "SUMMARY:"+escapeCalendar.Replace(title))
		calendarLine(&b, "END:VEVENT")
	}
	if in.Format == "ical" {
		calendarLine(&b, "END:VCALENDAR")
	}
	return record{"format": in.Format, "content": b.String(), "count": len(meals)}, nil
}
