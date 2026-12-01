package epg

import (
	"slices"
	"testing"
	"time"
)

func TestProgrammeCivilDaysCapsLongProgramme(t *testing.T) {
	start := time.Date(2, 1, 1, 0, 0, 0, 0, time.UTC)
	stop := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	count := 0
	for day := range ProgrammeCivilDays(start, stop, time.UTC) {
		if count >= 366 {
			t.Fatal("programme yielded more than 366 dates")
		}
		if want := start.AddDate(0, 0, count); !day.Equal(want) {
			t.Fatalf("date %d = %v, want %v", count, day, want)
		}
		count++
	}
	if count != 366 {
		t.Fatalf("programme yielded %d dates, want 366", count)
	}
}

func TestProgrammeCivilDaysUsesStartLocationForLeapYear(t *testing.T) {
	loc := time.FixedZone("UTC+09", 9*60*60)
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, loc)
	stop := start.AddDate(1, 0, 0)
	days := slices.Collect(ProgrammeCivilDays(start, stop, nil))
	if len(days) != 366 {
		t.Fatalf("leap year yielded %d dates, want 366", len(days))
	}
	for i, day := range days {
		if want := start.AddDate(0, 0, i); day != want {
			t.Fatalf("date %d = %v, want %v", i, day, want)
		}
	}
}
