package config

import (
	"testing"
	"time"
)

func at(text string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", text)
	if err != nil {
		panic(err)
	}
	return t
}

// dueInHour is whether a schedule fires in the clock hour around t.
func dueInHour(s *Schedule, t time.Time) bool {
	start := t.UTC().Truncate(time.Hour)
	return s.DueBetween(start.Add(-time.Minute), start.Add(59*time.Minute))
}

func TestDueBetween(t *testing.T) {
	schedule, _ := ParseSchedule("30 3 * * *")
	if !schedule.DueBetween(at("2026-12-12 03:29"), at("2026-12-12 03:30")) {
		t.Error("the minute itself is due")
	}
	if schedule.DueBetween(at("2026-12-12 03:30"), at("2026-12-12 03:31")) {
		t.Error("a minute already looked at is not due again")
	}
	if !schedule.DueBetween(at("2026-12-10 12:00"), at("2026-12-12 01:00")) {
		t.Error("a slot missed while the gardener was down is caught up")
	}
	if schedule.DueBetween(at("2026-11-01 00:00"), at("2026-12-12 01:00")) {
		t.Error("past a week, only the last minute counts")
	}
	if schedule.DueBetween(time.Time{}, at("2026-12-12 03:31")) {
		t.Error("with no last look, only the current minute counts")
	}
}

func TestCronDueInHour(t *testing.T) {
	cases := []struct {
		expression string
		now        string
		due        bool
	}{
		{"0 3 * * *", "2026-12-12 03:23", true},
		{"0 3 * * *", "2026-12-12 04:23", false},
		{"30 3 * * *", "2026-12-12 03:05", true}, // whole hours
		{"*/15 * * * *", "2026-12-12 17:59", true},
		{"0 9 * * 1", "2026-12-14 09:10", true},  // a Monday
		{"0 9 * * 1", "2026-12-15 09:10", false}, // a Tuesday
		{"0 9 * * 7", "2026-12-13 09:10", true},  // 7 is Sunday
		{"0 0 1 * *", "2026-12-01 00:40", true},
		{"0 0 1 * *", "2026-12-02 00:40", false},
		{"0 0 1 * 1", "2026-12-07 00:10", true}, // day of month or weekday
		{"0 12 * 6-8 *", "2026-07-04 12:00", true},
		{"0 12 * 6-8 *", "2026-12-04 12:00", false},
		{"0 1,13 * * *", "2026-12-04 13:30", true},
	}
	for _, c := range cases {
		schedule, err := ParseSchedule(c.expression)
		if err != nil {
			t.Fatalf("%s: %v", c.expression, err)
		}
		if got := dueInHour(schedule, at(c.now)); got != c.due {
			t.Errorf("%q at %s: due %v, want %v", c.expression, c.now, got, c.due)
		}
	}
}

func TestBadCron(t *testing.T) {
	for _, expression := range []string{"* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "a * * * *", "*/0 * * * *", "5-1 * * * *"} {
		if _, err := ParseSchedule(expression); err == nil {
			t.Errorf("%q should not parse", expression)
		}
	}
}

func TestAliasSlotsAreStableAndSpread(t *testing.T) {
	daily, _ := ParseSchedule("daily")
	first := daily.Slot("owner/repo", "deps").Expression
	if again := daily.Slot("owner/repo", "deps").Expression; again != first {
		t.Fatalf("slot changed: %s then %s", first, again)
	}
	hours := map[string]bool{}
	for _, repo := range []string{"a/a", "b/b", "c/c", "d/d", "e/e", "f/f", "g/g", "h/h"} {
		hours[daily.Slot(repo, "deps").Expression] = true
	}
	if len(hours) < 3 {
		t.Fatalf("eight repositories share %d slots", len(hours))
	}
	weekly, _ := ParseSchedule("weekly")
	monthly, _ := ParseSchedule("monthly")
	slot := monthly.Slot("owner/repo", "audit")
	if slot.Alias != "" || slot.Expression == "" {
		t.Fatalf("monthly slot %+v", slot)
	}
	// Each alias fires exactly that often.
	start := at("2026-01-01 00:00")
	count := func(s *Schedule, days int) int {
		n := 0
		for hour := 0; hour < days*24; hour++ {
			if dueInHour(s, start.Add(time.Duration(hour)*time.Hour)) {
				n++
			}
		}
		return n
	}
	if n := count(daily.Slot("o/r", "t"), 14); n != 14 {
		t.Fatalf("daily ran %d times in 14 days", n)
	}
	if n := count(weekly.Slot("o/r", "t"), 28); n != 4 {
		t.Fatalf("weekly ran %d times in 28 days", n)
	}
	if n := count(monthly.Slot("o/r", "t"), 365); n != 12 {
		t.Fatalf("monthly ran %d times in a year", n)
	}
}
