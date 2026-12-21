// Package schedule evaluates cron expressions and decides which fire times are
// due, missed or upcoming.
package schedule

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Parse reads a standard 5-field cron expression (or @daily and friends) that
// is evaluated in loc.
func Parse(expr string, loc *time.Location) (cron.Schedule, error) {
	expr = strings.TrimSpace(expr)
	if strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ=") || strings.HasPrefix(expr, "@every") {
		return nil, errors.New("use a 5-field cron expression; the timezone is set separately")
	}
	s, err := cron.ParseStandard(Normalize(expr))
	if err != nil {
		return nil, err
	}
	if spec, ok := s.(*cron.SpecSchedule); ok {
		spec.Location = loc
	}
	if s.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, loc)).IsZero() {
		return nil, errors.New("this schedule never fires")
	}
	return s, nil
}

// Normalize rewrites day-of-week 7 (Sunday in system cron) to 0.
func Normalize(expr string) string {
	f := strings.Fields(expr)
	if len(f) != 5 || !strings.Contains(f[4], "7") {
		return expr
	}
	var out []string
	for _, part := range strings.Split(f[4], ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		switch {
		case part == "7":
			out = append(out, "0")
		case isRange && hi == "7":
			n, err := strconv.Atoi(lo)
			if err != nil || n < 0 || n > 7 {
				out = append(out, part)
				continue
			}
			if n < 7 {
				out = append(out, lo+"-6")
			}
			out = append(out, "0")
		default:
			out = append(out, part)
		}
	}
	f[4] = strings.Join(out, ",")
	return strings.Join(f, " ")
}

// NextN returns the n fire times after from.
func NextN(s cron.Schedule, from time.Time, n int) []time.Time {
	out := make([]time.Time, 0, n)
	for i := 0; i < n; i++ {
		from = s.Next(from)
		if from.IsZero() {
			break
		}
		out = append(out, from)
	}
	return out
}

// Due reports what happened between last (the latest fire time already
// handled) and now. fire is the most recent fire time in (last, now] when it is
// younger than window. missed is true when fire times exist but all of them are
// older than window. However many runs were missed, at most one is returned.
func Due(s cron.Schedule, last, now time.Time, window time.Duration) (fire time.Time, missed bool) {
	first := s.Next(last)
	if first.IsZero() || first.After(now) {
		return time.Time{}, false
	}
	// Only fire times inside the window matter; do not walk a long downtime.
	from := last
	if cut := now.Add(-window - time.Second); cut.After(from) {
		from = cut
	}
	for t := s.Next(from); !t.IsZero() && !t.After(now); t = s.Next(t) {
		fire = t
	}
	if fire.IsZero() || now.Sub(fire) > window {
		return time.Time{}, true
	}
	return fire, false
}

// Interval is the gap between the next two fire times after now.
func Interval(s cron.Schedule, now time.Time) time.Duration {
	next := NextN(s, now, 2)
	if len(next) < 2 {
		return 0
	}
	return next[1].Sub(next[0])
}
