package web

import (
	"testing"
	"time"
)

func TestCron(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04", s, ny)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	for _, tc := range []struct{ spec, from, want string }{
		{"@daily", "2026-12-27 21:30", "2026-12-28 00:00"},
		{"30 4 * * *", "2026-12-27 21:30", "2026-12-28 04:30"},
		{"30 4 * * *", "2026-12-28 04:29", "2026-12-28 04:30"},
		{"30 4 * * *", "2026-12-28 04:30", "2026-12-29 04:30"}, // strictly after
		{"*/15 * * * *", "2026-12-27 21:31", "2026-12-27 21:45"},
		{"5/20 * * * *", "2026-12-27 21:30", "2026-12-27 21:45"},
		{"0 3 * * 1-5", "2026-12-26 12:00", "2026-12-28 03:00"}, // Sat → Mon
		{"0 3 * * 7", "2026-12-21 12:00", "2026-12-27 03:00"},   // 7 = Sunday
		{"0 0 1 * 1", "2026-12-27 12:00", "2026-12-28 00:00"},   // day OR weekday (Mon 28th)
		{"0 0 1,15 * *", "2026-12-27 12:00", "2027-01-01 00:00"},
		{"0 12 29 2 *", "2026-03-01 00:00", "2028-02-29 12:00"},
		{"30 2 * * *", "2026-03-07 23:00", "2026-03-08 03:30"}, // DST gap: 02:30 doesn't exist
		{"30 1 * * *", "2026-11-01 01:45", "2026-11-02 01:30"}, // clocks go back: once a day
		{"@weekly", "2026-12-27 00:00", "2027-01-03 00:00"},
	} {
		c, err := ParseCron(tc.spec)
		if err != nil {
			t.Errorf("%s: %v", tc.spec, err)
			continue
		}
		if got := c.Next(at(tc.from)); !got.Equal(at(tc.want)) {
			t.Errorf("%s after %s: %s, want %s", tc.spec, tc.from, got.Format("2006-01-02 15:04 MST"), tc.want)
		}
	}
	if c, _ := ParseCron("0 0 31 2 *"); !c.Next(at("2026-01-01 00:00")).IsZero() {
		t.Error("Feb 31 should never match")
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8",
		"*/0 * * * *", "5-1 * * * *", "a * * * *", "@yearly"} {
		if _, err := ParseCron(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
