package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// parseSince turns the --since argument into a unix millisecond timestamp.
// It accepts RFC3339, a local date or date and time ("2026-12-31 10:00"),
// a time of day (today), a unix timestamp in seconds or milliseconds, or a
// duration before now such as 2h, 30m, 2d or 1w.
func parseSince(s string, now time.Time) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("--since needs a time, like 2h or \"2026-12-31 10:00\"")
	}
	if d, ok := parseSinceDuration(s); ok {
		if d < 0 {
			return 0, fmt.Errorf("invalid --since time %q: duration can't be negative", s)
		}
		return now.Add(-d).UnixMilli(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli(), nil
	}
	loc := now.Location()
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
		"20060102",
	} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t.UnixMilli(), nil
		}
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			y, m, d := now.Date()
			return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, loc).UnixMilli(), nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= 0 {
		if len(s) >= 13 {
			return n, nil // unix milliseconds
		}
		return n * 1000, nil // unix seconds
	}
	return 0, fmt.Errorf("invalid --since time %q; use a date and time like \"2026-12-31 10:00\", RFC3339, a unix timestamp, or a duration like 2h", s)
}

// parseSinceDuration parses a duration before now, also allowing d and w
// units that time.ParseDuration doesn't know.
func parseSinceDuration(s string) (time.Duration, bool) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, true
	}
	var total time.Duration
	for rest := s; rest != ""; {
		i := 0
		for i < len(rest) && ((rest[i] >= '0' && rest[i] <= '9') || rest[i] == '.') {
			i++
		}
		if i == 0 || i == len(rest) {
			return 0, false
		}
		n, err := strconv.ParseFloat(rest[:i], 64)
		if err != nil {
			return 0, false
		}
		var unit time.Duration
		switch rest[i] {
		case 'd':
			unit = 24 * time.Hour
		case 'w':
			unit = 7 * 24 * time.Hour
		default:
			return 0, false
		}
		total += time.Duration(n * float64(unit))
		rest = rest[i+1:]
	}
	return total, true
}
