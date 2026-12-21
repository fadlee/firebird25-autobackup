package retention

import (
	"reflect"
	"testing"
	"time"
	_ "time/tzdata"
)

func at(t *testing.T, loc *time.Location, s string) time.Time {
	t.Helper()
	v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestApply(t *testing.T) {
	jakarta, _ := time.LoadLocation("Asia/Jakarta")
	newYork, _ := time.LoadLocation("America/New_York")
	cases := []struct {
		name    string
		loc     *time.Location
		now     string
		policy  Policy
		backups []string // newest first
		kept    []string
		pinned  string // backup marked keep_forever
	}{
		{
			name: "zero policy keeps only the newest", loc: jakarta, now: "2026-03-01 00:00",
			policy:  Policy{Mode: "gfs"},
			backups: []string{"2026-01-02 02:00", "2026-01-01 02:00"},
			kept:    []string{"2026-01-02 02:00"},
		},
		{
			name: "keep last and keep forever", loc: jakarta, now: "2026-03-01 00:00",
			policy:  Policy{Mode: "gfs", KeepLast: 2},
			backups: []string{"2026-01-04 02:00", "2026-01-03 02:00", "2026-01-02 02:00", "2026-01-01 02:00"},
			kept:    []string{"2026-01-04 02:00", "2026-01-03 02:00", "2026-01-01 02:00"},
			pinned:  "2026-01-01 02:00",
		},
		{
			name: "simple window", loc: jakarta, now: "2026-01-10 03:00",
			policy:  Simple(7, 0),
			backups: []string{"2026-01-10 02:00", "2026-01-04 02:00", "2026-01-03 04:00", "2026-01-03 02:00"},
			kept:    []string{"2026-01-10 02:00", "2026-01-04 02:00", "2026-01-03 04:00"},
		},
		{
			name: "daily keeps the newest of each day, only days with backups count", loc: jakarta, now: "2026-03-01 00:00",
			policy:  Policy{Mode: "gfs", Daily: 2},
			backups: []string{"2026-01-09 14:00", "2026-01-09 02:00", "2026-01-05 14:00", "2026-01-05 02:00", "2026-01-04 02:00"},
			kept:    []string{"2026-01-09 14:00", "2026-01-05 14:00"},
		},
		{
			// 2020-12-28..2021-01-03 is ISO week 53 of 2020.
			name: "ISO week 53", loc: jakarta, now: "2021-03-01 00:00",
			policy:  Policy{Mode: "gfs", Weekly: 3},
			backups: []string{"2021-01-04 02:00", "2021-01-03 02:00", "2021-01-01 02:00", "2020-12-28 02:00", "2020-12-27 02:00", "2020-12-20 02:00"},
			kept:    []string{"2021-01-04 02:00", "2021-01-03 02:00", "2020-12-27 02:00"},
		},
		{
			name: "month boundaries", loc: jakarta, now: "2026-06-01 00:00",
			policy:  Policy{Mode: "gfs", Monthly: 3},
			backups: []string{"2026-03-01 00:00", "2026-02-28 23:59", "2026-02-01 02:00", "2026-01-31 23:59", "2025-12-31 02:00"},
			kept:    []string{"2026-03-01 00:00", "2026-02-28 23:59", "2026-01-31 23:59"},
		},
		{
			// US fall-back on 2026-11-01: the day has 25 hours but stays one day.
			name: "DST", loc: newYork, now: "2026-12-01 00:00",
			policy:  Policy{Mode: "gfs", Daily: 2},
			backups: []string{"2026-11-01 23:30", "2026-11-01 00:30", "2026-10-31 23:30", "2026-10-31 00:30"},
			kept:    []string{"2026-11-01 23:30", "2026-10-31 23:30"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var items []Item
			for i, s := range c.backups {
				items = append(items, Item{ID: int64(len(c.backups) - i), Time: at(t, c.loc, s).UTC(), KeepForever: s == c.pinned})
			}
			keep, del := Apply(items, c.policy, c.loc, at(t, c.loc, c.now))
			var got []string
			for _, k := range keep {
				got = append(got, k.Time.In(c.loc).Format("2006-01-02 15:04"))
			}
			if !reflect.DeepEqual(got, c.kept) {
				t.Errorf("kept %v, want %v", got, c.kept)
			}
			if len(keep)+len(del) != len(items) {
				t.Errorf("items lost: %d + %d != %d", len(keep), len(del), len(items))
			}
		})
	}
}
