package main

import (
	"testing"
	"time"
)

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.Local)
	at := func(y int, m time.Month, d, h, min, sec int) int64 {
		return time.Date(y, m, d, h, min, sec, 0, time.Local).UnixMilli()
	}
	tests := []struct {
		arg  string
		want int64
	}{
		{"2h", at(2026, 12, 31, 10, 0, 0)},
		{"30m", at(2026, 12, 31, 11, 30, 0)},
		{"1h30m", at(2026, 12, 31, 10, 30, 0)},
		{"2d", at(2026, 12, 29, 12, 0, 0)},
		{"1w", at(2026, 12, 24, 12, 0, 0)},
		{"2026-12-31 10:30", at(2026, 12, 31, 10, 30, 0)},
		{"2026-12-31 10:30:15", at(2026, 12, 31, 10, 30, 15)},
		{"2026-12-31T10:30", at(2026, 12, 31, 10, 30, 0)},
		{"2026-12-31", at(2026, 12, 31, 0, 0, 0)},
		{"20261231", at(2026, 12, 31, 0, 0, 0)},
		{"10:30", at(2026, 12, 31, 10, 30, 0)},
		{"2026-12-30T10:30:00Z", time.Date(2026, 12, 30, 10, 30, 0, 0, time.UTC).UnixMilli()},
		{"1767177000", 1767177000 * 1000},
		{"1767177000000", 1767177000000},
	}
	for _, tt := range tests {
		got, err := parseSince(tt.arg, now)
		if err != nil {
			t.Errorf("parseSince(%q): %v", tt.arg, err)
			continue
		}
		if got != tt.want {
			t.Errorf("parseSince(%q) = %d, want %d", tt.arg, got, tt.want)
		}
	}
	for _, bad := range []string{"", "nonsense", "1x", "-1h", "-5"} {
		if _, err := parseSince(bad, now); err == nil {
			t.Errorf("parseSince(%q) succeeded, want error", bad)
		}
	}
}
