// Package retention implements the GFS (keep-all window, daily, weekly,
// monthly, keep-last) rule for the backups of one database at one destination.
package retention

import (
	"errors"
	"sort"
	"time"
)

// Policy is stored as JSON per plan and destination.
type Policy struct {
	Mode        string `json:"mode"` // "gfs" or "simple"
	Days        int    `json:"days,omitempty"`
	KeepAllDays int    `json:"keep_all_days,omitempty"`
	Daily       int    `json:"daily,omitempty"`
	Weekly      int    `json:"weekly,omitempty"`
	Monthly     int    `json:"monthly,omitempty"`
	KeepLast    int    `json:"keep_last"`
}

// Default is the policy offered for a new destination of a plan.
func Default() Policy {
	return Policy{Mode: "gfs", KeepAllDays: 2, Daily: 7, Weekly: 4, Monthly: 12, KeepLast: 3}
}

// Simple keeps everything for days, and at least keepLast backups.
func Simple(days, keepLast int) Policy {
	return Policy{Mode: "simple", Days: days, KeepLast: keepLast}
}

// Validate rejects unknown modes and negative numbers.
func (p Policy) Validate() error {
	if p.Mode != "gfs" && p.Mode != "simple" {
		return errors.New(`retention mode must be "gfs" or "simple"`)
	}
	for _, n := range []int{p.Days, p.KeepAllDays, p.Daily, p.Weekly, p.Monthly, p.KeepLast} {
		if n < 0 || n > 100000 {
			return errors.New("retention values must be between 0 and 100000")
		}
	}
	return nil
}

// Item is one existing backup.
type Item struct {
	ID          int64
	Time        time.Time
	KeepForever bool
}

// Apply splits items into those to keep and those to delete. Calendar days,
// ISO weeks and months are computed in loc. The newest item is always kept.
func Apply(items []Item, p Policy, loc *time.Location, now time.Time) (keep, del []Item) {
	sorted := append([]Item(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].Time.Equal(sorted[j].Time) {
			return sorted[i].Time.After(sorted[j].Time)
		}
		return sorted[i].ID > sorted[j].ID
	})
	if p.Mode == "simple" {
		p.KeepAllDays, p.Daily, p.Weekly, p.Monthly = p.Days, 0, 0, 0
	}
	window := time.Duration(p.KeepAllDays) * 24 * time.Hour

	type bucket struct {
		limit int
		key   func(time.Time) [2]int
		seen  map[[2]int]bool
	}
	buckets := []*bucket{
		{limit: p.Daily, key: func(t time.Time) [2]int { return [2]int{t.Year(), t.YearDay()} }},
		{limit: p.Weekly, key: func(t time.Time) [2]int { y, w := t.ISOWeek(); return [2]int{y, w} }},
		{limit: p.Monthly, key: func(t time.Time) [2]int { return [2]int{t.Year(), int(t.Month())} }},
	}
	for _, b := range buckets {
		b.seen = map[[2]int]bool{}
	}

	for i, it := range sorted {
		kept := i == 0 || i < p.KeepLast || it.KeepForever || (window > 0 && now.Sub(it.Time) < window)
		for _, b := range buckets {
			k := b.key(it.Time.In(loc))
			// Newest first, so the first item of a bucket is its newest.
			if !b.seen[k] && len(b.seen) < b.limit {
				b.seen[k] = true
				kept = true
			}
		}
		if kept {
			keep = append(keep, it)
		} else {
			del = append(del, it)
		}
	}
	return keep, del
}
