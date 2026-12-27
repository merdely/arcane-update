package web

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Cron is a standard 5-field schedule (minute hour day-of-month month day-of-week)
// with *, lists, ranges and steps, or one of @hourly, @daily (@midnight), @weekly,
// @monthly. Day of week is 0–7 (0 and 7 are Sunday). As in Vixie cron, when both
// day fields are restricted a day matches if either does.
type Cron struct {
	spec                     string
	min, hour, dom, mon, dow uint64 // bit sets
	domStar, dowStar         bool
}

var cronAliases = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *",
	"@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *",
}

// ParseCron parses a schedule.
func ParseCron(spec string) (*Cron, error) {
	s := strings.TrimSpace(spec)
	if a, ok := cronAliases[strings.ToLower(s)]; ok {
		s = a
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return nil, fmt.Errorf("schedule %q: want 5 fields (minute hour day month weekday) or @daily etc.", spec)
	}
	c := &Cron{spec: spec, domStar: f[2] == "*", dowStar: f[4] == "*"}
	var err error
	for _, p := range []struct {
		dst    *uint64
		field  string
		lo, hi int
		name   string
	}{{&c.min, f[0], 0, 59, "minute"}, {&c.hour, f[1], 0, 23, "hour"}, {&c.dom, f[2], 1, 31, "day of month"},
		{&c.mon, f[3], 1, 12, "month"}, {&c.dow, f[4], 0, 7, "day of week"}} {
		if *p.dst, err = cronField(p.field, p.lo, p.hi); err != nil {
			return nil, fmt.Errorf("schedule %q: %s: %w", spec, p.name, err)
		}
	}
	if c.dow&(1<<7) != 0 {
		c.dow |= 1
	}
	return c, nil
}

func cronField(f string, lo, hi int) (uint64, error) {
	var set uint64
	for _, part := range strings.Split(f, ",") {
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepS)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("bad step %q", stepS)
			}
			step = n
		}
		a, b := lo, hi
		if rng != "*" {
			as, bs, isRange := strings.Cut(rng, "-")
			var err error
			if a, err = strconv.Atoi(as); err != nil {
				return 0, fmt.Errorf("bad value %q", as)
			}
			b = a
			if isRange {
				if b, err = strconv.Atoi(bs); err != nil {
					return 0, fmt.Errorf("bad value %q", bs)
				}
			} else if hasStep {
				b = hi // "5/15" = from 5 every 15
			}
		}
		if a < lo || b > hi || a > b {
			return 0, fmt.Errorf("%q out of range %d-%d", part, lo, hi)
		}
		for i := a; i <= b; i += step {
			set |= 1 << i
		}
	}
	return set, nil
}

func (c *Cron) String() string { return c.spec }

func (c *Cron) dayMatches(t time.Time) bool {
	dom := c.dom&(1<<t.Day()) != 0
	dow := c.dow&(1<<int(t.Weekday())) != 0
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dow
	case c.dowStar:
		return dom
	default:
		return dom || dow
	}
}

// Next is the first matching minute after t (in t's location), or the zero time if
// there is none within five years (e.g. "0 0 31 2 *"). Matching is on wall-clock
// time, so a time skipped by a daylight-saving change (02:30 when clocks jump from
// 02:00 to 03:00) runs at the same offset after the jump (03:30), as cron does.
func (c *Cron) Next(t time.Time) time.Time {
	loc := t.Location()
	// w carries the wall-clock fields; UTC has no DST to get in the way
	w := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC).Add(time.Minute)
	end := w.AddDate(5, 0, 0)
	for w.Before(end) {
		switch {
		case c.mon&(1<<int(w.Month())) == 0:
			w = time.Date(w.Year(), w.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !c.dayMatches(w):
			w = time.Date(w.Year(), w.Month(), w.Day()+1, 0, 0, 0, 0, time.UTC)
		case c.hour&(1<<w.Hour()) == 0:
			w = w.Truncate(time.Hour).Add(time.Hour)
		case c.min&(1<<w.Minute()) == 0:
			w = w.Add(time.Minute)
		default:
			r := time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), 0, 0, loc)
			if r.Hour() != w.Hour() || r.Minute() != w.Minute() {
				// in a DST gap (Go may resolve it either way): use the offset from
				// before the jump, which lands the same distance after it
				_, before := r.Add(-12 * time.Hour).Zone()
				r = time.Unix(w.Unix()-int64(before), 0).In(loc)
			}
			if r.After(t) {
				return r
			}
			w = w.Add(time.Minute) // a repeated hour (clocks going back) already passed
		}
	}
	return time.Time{}
}
