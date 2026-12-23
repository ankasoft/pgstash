package ui

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/ankasoft/pgstash/internal/repo"
)

// clean makes text from outside safe to show: names, errors and logs may contain
// anything, also commands for the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, ansi.Strip(s))
}

// cleanLines is like clean, but keeps the lines apart.
func cleanLines(s string) []string {
	var out []string
	for l := range strings.Lines(s) {
		out = append(out, clean(strings.ReplaceAll(strings.TrimRight(l, "\r\n"), "\t", "    ")))
	}
	return out
}

// box cuts and fills text to an exact size, with a margin on the left.
func box(s string, w, h int) string {
	lines := strings.Split(s, "\n")
	out := make([]string, h)
	for i := range out {
		if i < len(lines) {
			out[i] = " " + ansi.Truncate(lines[i], w, "…")
		}
	}
	return strings.Join(out, "\n")
}

// spread puts two texts at both ends of a line.
func spread(left, right string, w int) string {
	gap := w - ansi.StringWidth(left) - ansi.StringWidth(right)
	if gap < 1 {
		return ansi.Truncate(left, w, "…")
	}
	return left + strings.Repeat(" ", gap) + right
}

// pad cuts or fills text to a width.
func pad(s string, w int) string {
	s = ansi.Truncate(s, w, "…")
	return s + strings.Repeat(" ", max(0, w-ansi.StringWidth(s)))
}

func wrap(s string, w int) string { return ansi.Wrap(s, max(w, 10), " ") }

// window returns the part of a list that contains the cursor.
func window(n, at, h int) (from, to int) {
	if n <= h {
		return 0, n
	}
	from = min(max(0, at-h/2), n-h)
	return from, from + h
}

// ago is a short, rounded distance in time.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < 2*time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

func duration(d time.Duration) string {
	d = d.Round(time.Second)
	if d >= time.Hour {
		return fmt.Sprintf("%d h %02d min", int(d.Hours()), int(d.Minutes())%60)
	}
	if d >= time.Minute {
		return fmt.Sprintf("%d min %02d s", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%d s", int(d.Seconds()))
}

// moment shows a time in the time zone of this machine, without the date if it is
// today.
func moment(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	if t.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return t.Format("15:04")
	}
	if t.Year() == now.Year() {
		return t.Format("2 Jan 15:04")
	}
	return t.Format("2 Jan 2006 15:04")
}

func dayName(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	switch t.Format(time.DateOnly) {
	case now.Format(time.DateOnly):
		return "Today"
	case now.AddDate(0, 0, -1).Format(time.DateOnly):
		return "Yesterday"
	}
	return t.Format("Monday 2 January 2006")
}

var classNames = map[string]string{
	repo.ClassFull: "full", repo.ClassDaily: "daily", repo.ClassHourly4: "4-hourly", repo.ClassFrequent: "frequent", repo.ClassDump: "pg_dump",
}

func bar(share float64, w int) string {
	n := int(min(max(share, 0), 1) * float64(w))
	return strings.Repeat("█", n) + strings.Repeat("░", w-n)
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}
