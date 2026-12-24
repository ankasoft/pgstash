// Package schedule decides which backup is due.
package schedule

import (
	"fmt"
	"time"

	"github.com/ankasoft/pgstash/internal/repo"
)

// Tick is how often the timer starts pgstash. Backup times fall on it.
const Tick = 15 * time.Minute

// Clock is a time of day.
type Clock struct{ Hour, Minute int }

// ParseClock reads a time such as 03:00.
func ParseClock(s string) (Clock, error) {
	t, err := time.Parse("15:04", s)
	if err != nil || t.Minute()%15 != 0 {
		return Clock{}, fmt.Errorf("%q is not a time like 03:00 on a quarter of an hour", s)
	}
	return Clock{t.Hour(), t.Minute()}, nil
}

// on returns the moment with this time of day. If the clocks are put forward and
// skip it, it is the first quarter of an hour after that.
func (c Clock) on(day time.Time) time.Time {
	date := func(h, m int) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, day.Location())
	}
	t := date(c.Hour, c.Minute)
	if t.Hour() == c.Hour && t.Minute() == c.Minute {
		return t
	}
	for t = t.Add(-4 * time.Hour); t.Day() != day.Day() || t.Hour()*60+t.Minute() < c.Hour*60+c.Minute; t = t.Add(Tick) {
	}
	return t
}

// last returns the newest moment with this time of day that is not after now.
func (c Clock) last(now time.Time) time.Time {
	t := c.on(now)
	if t.After(now) {
		t = c.on(now.AddDate(0, 0, -1))
	}
	return t
}

// Settings is the schedule of one server.
type Settings struct {
	Every   time.Duration // between frequent backups
	Night   Clock         // when full and daily backups are taken
	Window  time.Duration // how long after Night a full backup may start
	FullDay time.Weekday
	Dump    string // off, daily or weekly
	DumpAt  Clock
}

// Values of Settings.Dump.
const (
	DumpOff    = "off"
	DumpDaily  = "daily"
	DumpWeekly = "weekly"
)

// History is what happened so far. Times are when a backup was started.
type History struct {
	Published map[string]time.Time // the last published backup of each class
	Read      map[string]time.Time // the last time the server was read, successful or not
	NeedsFull bool                 // incremental backups are impossible until the next full one
}

func newest(m map[string]time.Time, classes ...string) (t time.Time) {
	for _, c := range classes {
		if m[c].After(t) {
			t = m[c]
		}
	}
	return t
}

// fix replaces times in the future. The clock was wrong then, and waiting for
// that moment could mean no backups for years.
func (h History) fix(now time.Time) History {
	past := func(m map[string]time.Time) map[string]time.Time {
		out := map[string]time.Time{}
		for c, t := range m {
			if t.After(now.Add(time.Hour)) {
				t = time.Unix(0, 0)
			}
			out[c] = t
		}
		return out
	}
	h.Published, h.Read = past(h.Published), past(h.Read)
	return h
}

// weekly returns the last Night on FullDay.
func (s Settings) weekly(now time.Time) time.Time { return LastWeekly(now, s.FullDay, s.Night) }

// LastWeekly returns the newest moment on this day of the week and at this time that
// is not after now.
func LastWeekly(now time.Time, day time.Weekday, at Clock) time.Time {
	t := at.last(now)
	for t.Weekday() != day {
		t = at.on(t.AddDate(0, 0, -1))
	}
	return t
}

// NextWeekly returns the first one after now.
func NextWeekly(now time.Time, day time.Weekday, at Clock) time.Time {
	t := at.on(now)
	for t.Weekday() != day || !t.After(now) {
		t = at.on(t.AddDate(0, 0, 1))
	}
	return t
}

// WaitsForFull reports that nothing but a full backup is possible.
func (h History) WaitsForFull() bool { return h.NeedsFull || h.Published[repo.ClassFull].IsZero() }

// Physical returns the class that is due, or an empty string.
//
// A full backup is the only one that puts real load on the server. It is taken
// at night only, and tried once per night: if it fails, the next night has
// another try, and incremental backups go on in the meantime if they can.
func (s Settings) Physical(now time.Time, h History) string {
	h = h.fix(now)
	tonight := s.Night.last(now)
	if h.WaitsForFull() || h.Published[repo.ClassFull].Before(s.weekly(now)) {
		if now.Sub(tonight) < s.Window && h.Read[repo.ClassFull].Before(tonight) {
			return repo.ClassFull
		}
	}
	if h.WaitsForFull() {
		return ""
	}
	fourHours := time.Date(now.Year(), now.Month(), now.Day(), now.Hour()/4*4, 0, 0, 0, now.Location())
	switch {
	case newest(h.Published, repo.ClassFull, repo.ClassDaily).Before(tonight):
		return repo.ClassDaily
	case newest(h.Published, repo.ClassFull, repo.ClassDaily, repo.ClassHourly4).Before(fourHours):
		return repo.ClassHourly4
	case newest(h.Published, repo.Classes...).Before(now.Truncate(s.Every)):
		return repo.ClassFrequent
	}
	return ""
}

// DumpDue reports whether pg_dump should run. It is tried once at each time.
func (s Settings) DumpDue(now time.Time, h History) bool {
	h = h.fix(now)
	at := s.DumpAt.last(now)
	switch s.Dump {
	case DumpDaily:
	case DumpWeekly:
		for at.Weekday() != s.FullDay {
			at = s.DumpAt.on(at.AddDate(0, 0, -1))
		}
	default:
		return false
	}
	return newest(h.Published, repo.ClassDump).Before(at) && h.Read[repo.ClassDump].Before(at)
}

// NextTick returns when the timer fires next.
func NextTick(now time.Time) time.Time { return now.Truncate(Tick).Add(Tick) }

// Next returns when something is due the next time, as far as we know now.
func (s Settings) Next(now time.Time, h History) time.Time {
	for t := NextTick(now); t.Sub(now) < 8*24*time.Hour; t = t.Add(Tick) {
		if s.Physical(t, h) != "" {
			return t
		}
	}
	return time.Time{}
}
