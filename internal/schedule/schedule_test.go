package schedule

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func TestDueCatchUp(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	s, err := Parse("0 2 * * *", loc)
	if err != nil {
		t.Fatal(err)
	}
	at := func(d, h int) time.Time { return time.Date(2026, 1, d, h, 0, 0, 0, loc) }
	window := 24 * time.Hour
	cases := []struct {
		name      string
		last, now time.Time
		window    time.Duration
		fire      time.Time
		missed    bool
	}{
		{"nothing due", at(1, 2), at(1, 23), window, time.Time{}, false},
		{"on time", at(1, 2), at(2, 2), window, at(2, 2), false},
		{"three hours late", at(1, 2), at(2, 5), window, at(2, 2), false},
		{"many missed, one run", at(1, 2), at(9, 5), window, at(9, 2), false},
		{"older than window", at(1, 2), at(4, 5), 2 * time.Hour, time.Time{}, true},
		{"window zero", at(1, 2), at(2, 5), 0, time.Time{}, true},
	}
	for _, c := range cases {
		fire, missed := Due(s, c.last, c.now, c.window)
		if !fire.Equal(c.fire) || missed != c.missed {
			t.Errorf("%s: got %v %v, want %v %v", c.name, fire, missed, c.fire, c.missed)
		}
	}
}

// A yearly-scale cron stopped for two days raises missed (spec acceptance 6).
func TestDueWeekly(t *testing.T) {
	s, _ := Parse("0 2 * * 1", time.UTC)
	last := time.Date(2026, 1, 5, 2, 0, 0, 0, time.UTC)
	fire, missed := Due(s, last, time.Date(2026, 1, 14, 5, 0, 0, 0, time.UTC), 24*time.Hour)
	if !fire.IsZero() || !missed {
		t.Fatal(fire, missed)
	}
}

func TestNextNAndParse(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	s, err := Parse("30 4 * * 7", loc)
	if err != nil {
		t.Fatal(err)
	}
	next := NextN(s, time.Date(2026, 12, 21, 12, 0, 0, 0, loc), 5)
	if len(next) != 5 || next[0].In(loc).Format("Mon 2006-01-02 15:04 MST") != "Sun 2026-12-27 04:30 WIB" {
		t.Fatal(next)
	}
	for _, bad := range []string{"", "* * *", "61 * * * *", "@every 1s", "TZ=UTC 0 2 * * *", "0 2 30 2 *"} {
		if _, err := Parse(bad, loc); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	for in, want := range map[string]string{"0 0 * * 1-7": "0 0 * * 1-6,0", "0 0 * * 7,3": "0 0 * * 0,3", "7 7 * * *": "7 7 * * *"} {
		if got := Normalize(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if Interval(s, time.Now()) != 7*24*time.Hour {
		t.Error("interval")
	}
}
