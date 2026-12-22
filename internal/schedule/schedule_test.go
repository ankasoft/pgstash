package schedule

import (
	"strings"
	"testing"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

func settings() Settings {
	return Settings{Every: 30 * time.Minute, Night: Clock{3, 0}, Window: 5 * time.Hour, FullDay: time.Sunday, Dump: DumpDaily, DumpAt: Clock{2, 0}}
}

func TestPhysical(t *testing.T) {
	at := func(s string) time.Time { // January 4th, 2026 is a Sunday
		v, err := time.Parse("01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v.AddDate(2026, 0, 0)
	}
	type m = map[string]time.Time
	full, daily, h4, freq := repo.ClassFull, repo.ClassDaily, repo.ClassHourly4, repo.ClassFrequent
	for _, c := range []struct {
		name, now string
		h         History
		want      string
	}{
		{"nothing yet, by day", "01-06 14:00", History{}, ""},
		{"nothing yet, at night", "01-06 03:00", History{}, full},
		{"nothing yet, tried tonight", "01-06 03:15", History{Read: m{full: at("01-06 03:00")}}, ""},
		{"nothing yet, next night", "01-07 03:00", History{Read: m{full: at("01-06 03:00")}}, full},
		{"weekly", "01-11 03:00", History{Published: m{full: at("01-04 03:00"), freq: at("01-11 02:30")}}, full},
		{"weekly, missed window", "01-11 09:00", History{Published: m{full: at("01-04 03:00"), freq: at("01-11 02:30")}}, daily},
		{"weekly failed, same night", "01-11 03:45", History{Published: m{full: at("01-04 03:00"), freq: at("01-11 02:30")}, Read: m{full: at("01-11 03:00")}}, daily},
		{"weekly failed, next night", "01-12 03:00", History{Published: m{full: at("01-04 03:00"), daily: at("01-11 03:45")}, Read: m{full: at("01-11 03:00")}}, full},
		{"after the weekly", "01-11 03:15", History{Published: m{full: at("01-11 03:00")}}, ""},
		{"daily", "01-12 03:00", History{Published: m{full: at("01-11 03:00"), freq: at("01-12 02:30")}}, daily},
		{"four hours", "01-12 04:00", History{Published: m{full: at("01-11 03:00"), daily: at("01-12 03:00"), freq: at("01-12 03:30")}}, h4},
		{"frequent", "01-12 04:30", History{Published: m{full: at("01-11 03:00"), daily: at("01-12 03:00"), h4: at("01-12 04:00")}}, freq},
		{"between two", "01-12 04:45", History{Published: m{full: at("01-11 03:00"), daily: at("01-12 03:00"), h4: at("01-12 04:00"), freq: at("01-12 04:30")}}, ""},
		{"catch up after a day off", "01-13 14:10", History{Published: m{full: at("01-11 03:00"), daily: at("01-12 03:00"), freq: at("01-12 04:30")}}, daily},
		{"needs a full, by day", "01-13 14:10", History{NeedsFull: true, Published: m{full: at("01-11 03:00")}}, ""},
		{"needs a full, at night", "01-14 03:00", History{NeedsFull: true, Published: m{full: at("01-11 03:00")}}, full},
		{"last backups from the future", "01-13 14:10", History{Published: m{full: at("01-11 03:00"), daily: at("01-13 03:00"), h4: at("11-13 12:00"), freq: at("11-13 14:00")}}, h4},
		{"only a full from the future, by day", "01-13 14:10", History{Published: m{full: at("11-11 03:00")}}, daily},
		{"only a full from the future, at night", "01-13 03:10", History{Published: m{full: at("11-11 03:00")}, Read: m{full: at("11-11 03:00")}}, full},
		{"manual full by day", "01-13 14:15", History{Published: m{full: at("01-13 14:05")}}, ""},
	} {
		if got := settings().Physical(at(c.now), c.h); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// A full month of ticks, in a zone where the clock changes twice a year.
func TestMonth(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	s := settings()
	h := History{Published: map[string]time.Time{}, Read: map[string]time.Time{}}
	count := map[string]int{}
	start := time.Date(2026, 3, 8, 3, 0, 0, 0, loc) // a Sunday
	for now := start; now.Before(start.AddDate(0, 0, 28)); now = now.Add(Tick) {
		if c := s.Physical(now, h); c != "" {
			h.Published[c], h.Read[c] = now, now
			count[c]++
		}
		if s.DumpDue(now, h) {
			h.Published[repo.ClassDump] = now
			count[repo.ClassDump]++
		}
	}
	t.Log(count)
	total := count[repo.ClassFull] + count[repo.ClassDaily] + count[repo.ClassHourly4] + count[repo.ClassFrequent]
	if count[repo.ClassFull] != 4 || count[repo.ClassDaily] != 24 || count[repo.ClassDump] < 28 || count[repo.ClassDump] > 29 {
		t.Errorf("unexpected number of backups: %v", count)
	}
	if want := 28*48 - 2; total < want-2 || total > want+2 { // one hour is missing
		t.Errorf("%d backups in 28 days, want about %d", total, want)
	}
}

func TestDumpDue(t *testing.T) {
	s := settings()
	now := time.Date(2026, 1, 7, 2, 0, 0, 0, time.UTC)
	h := History{}
	if !s.DumpDue(now, h) {
		t.Error("the first dump is not due")
	}
	h.Read = map[string]time.Time{repo.ClassDump: now}
	if s.DumpDue(now.Add(Tick), h) || !s.DumpDue(now.AddDate(0, 0, 1), h) {
		t.Error("a failed dump must be tried again the next day only")
	}
	s.Dump = DumpWeekly
	if s.DumpDue(now.AddDate(0, 0, 1), h) || !s.DumpDue(now.AddDate(0, 0, 4), h) {
		t.Error("weekly dumps are due on Sunday")
	}
	s.Dump = DumpOff
	if s.DumpDue(now, History{}) {
		t.Error("dumps are off")
	}
}

// The clocks skip 02:00 to 03:00 on this day.
func TestSkippedHour(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	s := settings()
	s.Night, s.DumpAt = Clock{2, 30}, Clock{2, 0}
	h := History{Published: map[string]time.Time{repo.ClassFull: time.Date(2026, 3, 1, 2, 30, 0, 0, loc)}, Read: map[string]time.Time{}}
	var full, dump []string
	for now := time.Date(2026, 3, 8, 0, 0, 0, 0, loc); now.Day() == 8; now = now.Add(Tick) {
		if c := s.Physical(now, h); c != "" {
			h.Published[c], h.Read[c] = now, now
			if c == repo.ClassFull {
				full = append(full, now.Format("15:04"))
			}
		}
		if s.DumpDue(now, h) {
			h.Published[repo.ClassDump] = now
			dump = append(dump, now.Format("15:04"))
		}
	}
	if strings.Join(full, " ") != "03:00" || strings.Join(dump, " ") != "00:00 03:00" {
		t.Errorf("full at %v, dumps at %v", full, dump)
	}
}
