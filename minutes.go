package main

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Both cloud and cache decoders use json.Number. -1 means unknown; zero
// minutes is a real value (for example, a no-cook recipe).
func numericValue(v any) int {
	switch n := v.(type) {
	case json.Number:
		return numericValue(n.String())
	case string:
		if value, err := strconv.ParseFloat(n, 64); err == nil {
			return numericValue(value)
		}
	case int:
		if n >= 0 {
			return n
		}
	case float64:
		if n >= 0 && n <= math.MaxInt32 {
			return int(math.Ceil(n))
		}
	}
	return -1
}

func minutes(r record, field string) int {
	if n := numericValue(r[field+"_minutes"]); n >= 0 {
		return n
	}
	return parseMinutes(r.str(field + "_time"))
}

var (
	timeText  = strings.NewReplacer("½", " 1/2", "¼", " 1/4", "¾", " 3/4", "⅓", " 1/3", "⅔", " 2/3", "–", "-", "—", "-")
	timeRange = regexp.MustCompile(`^(\d+)\s*(?:-|to)\s*(\d+)(.*)$`)
	timePart  = regexp.MustCompile(`^(?:(\d+)\s+)?(\d+/\d+|\d+(?:\.\d+)?)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m)\.?`)
)

// Parse whole durations only: a partial match in "20 min plus overnight"
// mustn't qualify as a quick recipe. Use the longer end of a range.
func parseMinutes(text string) int {
	s := strings.TrimSpace(timeText.Replace(strings.ToLower(text)))
	if n, err := strconv.ParseUint(s, 10, 31); err == nil {
		return int(n)
	}
	if h, m, ok := strings.Cut(s, ":"); ok && len(m) == 2 {
		hours, errH := strconv.ParseUint(h, 10, 24)
		mins, errM := strconv.ParseUint(m, 10, 6)
		if errH == nil && errM == nil && mins < 60 {
			return int(hours*60 + mins)
		}
	}
	if match := timeRange.FindStringSubmatch(s); match != nil {
		if strings.HasPrefix(match[3], "/") { // 1-1/2 hours
			s = match[1] + " " + match[2] + match[3]
		} else if numericValue(match[1]) <= numericValue(match[2]) {
			s = match[2] + match[3]
		}
	}
	var total float64
	for {
		part := timePart.FindStringSubmatch(s)
		if part == nil {
			return -1
		}
		num, denom, fraction := strings.Cut(part[2], "/")
		value, _ := strconv.ParseFloat(num, 64)
		if fraction {
			divisor, _ := strconv.ParseFloat(denom, 64)
			if divisor == 0 {
				return -1
			}
			value /= divisor
			whole, _ := strconv.ParseFloat(part[1], 64)
			value += whole
		} else if part[1] != "" {
			return -1
		}
		switch part[3][0] {
		case 'd':
			value *= 1440
		case 'h':
			value *= 60
		}
		total += value
		s = strings.TrimSpace(s[len(part[0]):])
		if s == "" {
			return numericValue(total)
		}
		s = strings.TrimSpace(strings.TrimPrefix(s, ","))
		s = strings.TrimPrefix(s, "and ")
	}
}
