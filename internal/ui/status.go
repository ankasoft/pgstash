package ui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/repo"
)

// statusScreen answers the first question: are my backups all right?
type statusScreen struct{ at int }

func (s *statusScreen) title() string     { return "" }
func (s *statusScreen) init(*app) tea.Cmd { return nil }

func (s *statusScreen) keys(a *app) []hint {
	switch {
	case a.over.missing || a.over.cfg != nil && len(a.over.servers) == 0:
		return []hint{{"enter", "set up backups"}, {"r", "restore from storage"}, {"q", "quit"}}
	case a.over.cfg == nil:
		return []hint{{"r", "restore from storage"}, {"q", "quit"}}
	}
	ks := []hint{{"b", "back up"}, {"r", "restore"}, {"l", "backups"}, {"s", "settings"}}
	if len(a.over.jobs) > 0 {
		ks = append(ks, hint{"j", "jobs"})
	}
	return append(ks, hint{"?", "help"}, hint{"q", "quit"})
}

func (s *statusScreen) current(a *app) *serverInfo {
	if len(a.over.servers) == 0 {
		return nil
	}
	s.at = min(s.at, len(a.over.servers)-1)
	return &a.over.servers[s.at]
}

func (s *statusScreen) update(a *app, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok || !a.ready {
		return nil
	}
	cur := s.current(a)
	switch k.String() {
	case "q":
		return tea.Quit
	case "?":
		return a.push(&helpScreen{})
	case "j":
		if len(a.over.jobs) > 0 {
			return a.push(&jobsScreen{})
		}
	case "up", "k":
		s.at = max(0, s.at-1)
	case "down":
		s.at++
	}
	if cur == nil {
		switch k.String() {
		case "enter":
			if a.over.err == nil {
				return a.push(newSetup(a))
			}
		case "r":
			return a.push(newOpenStorage(a))
		}
		return nil
	}
	switch k.String() {
	case "b":
		return a.push(&backupScreen{server: cur.name})
	case "l", "enter":
		return a.push(&listScreen{server: cur.name, cfg: a.over.cfg})
	case "r":
		return a.push(&listScreen{server: cur.name, cfg: a.over.cfg, restore: true})
	case "s":
		return a.push(newSettings(a, cur.name))
	case "R":
		return a.load(cur.name)
	case "w":
		if cur.Asked != "" {
			if a.be.withdraw(cur.name, cur.Request) {
				a.say("The request was withdrawn.")
			} else {
				a.say("Too late: the backup has started, or someone else asked for another one.")
			}
			return a.look()
		}
	}
	return nil
}

// firstRuns reports whether the only thing wrong is that the first backup isn't done.
func (s serverInfo) firstRuns() bool {
	return s.lastPoint().IsZero() && len(s.Problems) == 1 && len(s.Running) > 0
}

// verdict sums up all servers in one line.
func verdict(a *app) string {
	o := a.over
	var oldest, next time.Time
	bad, running, first := 0, 0, 0
	for i, s := range o.servers {
		if s.firstRuns() {
			first++
		} else if !s.Healthy || len(remoteProblems(a, s)) > 0 {
			bad++
		}
		running += len(s.Running)
		if t := s.lastPoint(); i == 0 || t.Before(oldest) {
			oldest = t
		}
		if !s.Next.IsZero() && (next.IsZero() || s.Next.Before(next)) {
			next = s.Next
		}
	}
	var facts []string
	if !oldest.IsZero() {
		facts = append(facts, "last recoverable point "+ago(a.now().Sub(oldest)))
	}
	if !next.IsZero() && o.timer != timerOff {
		facts = append(facts, "next backup "+moment(next, a.now()))
	}
	line := "   " + strings.Join(facts, " · ")
	switch {
	case bad > 0:
		return wrong.Bold(true).Render("▲ NEEDS ATTENTION") + line
	case o.timer == timerOff:
		return warn.Bold(true).Render("■ SCHEDULE IS OFF") + line
	case first > 0:
		return warn.Bold(true).Render("◌ TAKING THE FIRST BACKUP") + line
	case running > 0:
		return good.Bold(true).Render("● BACKING UP") + line
	}
	return good.Bold(true).Render("● ALL GOOD") + line
}

// remoteProblems says what storage lacks although this machine remembers it.
func remoteProblems(a *app, s serverInfo) (out []string) {
	st := a.stored[s.name]
	if st == nil {
		return nil
	}
	if st.err != nil {
		return []string{"storage could not be read: " + st.err.Error()}
	}
	if st.list == nil {
		return nil
	}
	for _, class := range append(slices.Clone(repo.Classes), repo.ClassDump) {
		b, ok := s.Last[class]
		// The newest backup of a class is never deleted by pgstash.
		if !ok || !b.PublishedAt.Before(st.list.at.Add(-time.Minute)) {
			continue
		}
		if !slices.ContainsFunc(st.list.usable, func(m *repo.Manifest) bool { return m.ID == b.ID }) {
			out = append(out, fmt.Sprintf("the last %s backup (%s) is missing or incomplete in storage", classNames[class], moment(b.StartedAt, a.now())))
		}
	}
	if n := len(st.list.bad); n > 0 {
		out = append(out, plural(n, "backup")+" in storage can't be used. Press l for details")
	}
	return out
}

func (s *statusScreen) view(a *app, w, h int) string {
	o := a.over
	switch {
	case !a.ready:
		return "\nReading..."
	case o.err != nil:
		text := "The configuration can't be used:\n\n" + wrong.Render(wrap(clean(o.err.Error()), w-2))
		if o.cfg == nil {
			text += "\n\nCorrect " + clean(o.path) + ", then look here again. Restoring from storage\nworks without it."
		}
		return "\n" + text
	case o.missing || len(o.servers) == 0:
		return welcome
	}
	cur := s.current(a)
	lines := []string{"", verdict(a), ""}
	name := 12
	for _, x := range o.servers {
		name = max(name, min(len(x.name)+2, 26))
	}
	row := func(a, b, c, d, e, f string) string {
		return pad(a, name) + pad(b, 9) + pad(c, 9) + pad(d, 15) + pad(e, 14) + f
	}
	lines = append(lines, faint.Render("  "+row("POSTGRES", "VERSION", "RUNS IN", "LAST BACKUP", "NEXT", "STATUS")))
	var rows []string
	for i, x := range o.servers {
		version, last, next := "–", "none", "–"
		if st := a.stored[x.name]; st != nil && st.list != nil && len(st.list.usable) > 0 {
			version = st.list.usable[len(st.list.usable)-1].Postgres.Version
		}
		if t := x.lastPoint(); !t.IsZero() {
			last = moment(t, a.now())
		}
		if !x.Next.IsZero() && o.timer != timerOff {
			next = moment(x.Next, a.now())
		}
		state := good.Render("● ok")
		switch {
		case x.firstRuns():
			state = warn.Render("◌ first one")
		case !x.Healthy || len(remoteProblems(a, x)) > 0:
			state = wrong.Render("▲ problem")
		case len(x.Running) > 0:
			state = good.Render("◌ running")
		case x.Asked != "":
			state = warn.Render("◌ requested")
		}
		l := row(clean(x.name), clean(version), x.where, last, next, state)
		if i == s.at {
			l = accent.Render("› ") + bold.Render(l)
		} else {
			l = "  " + l
		}
		rows = append(rows, l)
	}
	from, to := window(len(rows), s.at, max(3, h-16))
	lines = append(append(lines, rows[from:to]...), "")
	lines = append(lines, s.details(a, *cur, w)...)
	for _, j := range o.jobs {
		if j.Active() {
			lines = append(lines, "", warn.Render("◌ ")+clean(j.Title)+faint.Render("  running for "+duration(a.now().Sub(j.Created))+", press j"))
		} else if a.now().Sub(j.Created) < 24*time.Hour && j.State != job.Done && j.State != job.Cancelled {
			lines = append(lines, "", wrong.Render("▲ ")+clean(j.Title)+faint.Render("  "+j.State+", press j"))
			break
		}
	}
	return strings.Join(lines, "\n")
}

func (s *statusScreen) details(a *app, x serverInfo, w int) []string {
	var out []string
	add := func(label, text string) { out = append(out, faint.Render(pad(label, 14))+text) }
	for class, since := range x.Running {
		took := a.now().Sub(since)
		add("Running", classNames[class]+" backup for "+duration(took))
		if class != repo.ClassDump && took < 5*time.Minute && x.checkpoint != "fast" {
			add("", faint.Render("PostgreSQL first writes a slow, gentle checkpoint: up to 5 minutes"))
		}
	}
	if x.Asked != "" {
		add("Requested", classNames[x.Asked]+" backup, starts within a minute unless another one is being read (w to withdraw)")
	}
	for _, class := range append(slices.Clone(repo.Classes), repo.ClassDump) {
		if b, ok := x.Last[class]; ok {
			add("Last "+classNames[class], pad(moment(b.StartedAt, a.now()), 16)+pad(fsutil.Size(b.Bytes), 12)+faint.Render("took "+duration(b.PublishedAt.Sub(b.StartedAt))))
		}
	}
	if st := a.stored[x.name]; st != nil {
		switch {
		case st.list != nil:
			add("Storage", fmt.Sprintf("%s in %s", fsutil.Size(st.list.bytes()), plural(len(st.list.usable), "backup"))+faint.Render("  read "+ago(a.now().Sub(st.list.at))))
		case st.loading:
			add("Storage", faint.Render("reading..."))
		}
	}
	problems := append(slices.Clone(x.Problems), remoteProblems(a, x)...)
	if x.firstRuns() {
		problems = nil
	}
	for _, p := range problems {
		for i, l := range strings.Split(wrap(clean(p), w-4), "\n") {
			mark := "  "
			if i == 0 {
				mark = "▲ "
			}
			out = append(out, wrong.Render(mark+l))
		}
	}
	for _, n := range x.Notes {
		for _, l := range strings.Split(wrap(clean("Note: "+n), w-4), "\n") {
			out = append(out, faint.Render("  "+l))
		}
	}
	return out
}

const welcome = `
Welcome to pgstash. Nothing is set up on this machine yet.

  enter   Set up backups of a PostgreSQL server that runs here
  r       Restore a backup that is already in storage, for example because
          the old server is gone. You need the storage access and the private
          key, nothing else.`

type helpScreen struct{}

func (helpScreen) title() string     { return "Help" }
func (helpScreen) init(*app) tea.Cmd { return nil }
func (helpScreen) keys(*app) []hint  { return []hint{{"esc", "back"}} }
func (helpScreen) update(a *app, msg tea.Msg) tea.Cmd {
	if _, ok := msg.(tea.KeyPressMsg); ok {
		a.pop()
	}
	return nil
}
func (helpScreen) view(a *app, w, _ int) string {
	return "\n" + wrap(`You can close this program at any time. Backups and restores go on without it.

b  Back up now. The timer's pgstash takes the backup, so it keeps to the same limits.
r  Restore into a new directory. No live server is touched.
l  All backups in storage. Enter shows the details of one.
s  Schedule, limits, retention, notifications and tests.
j  Restores and other long jobs of the last 7 days.
R  Read storage again. This happens every 10 minutes by itself.

Everything here can also be done with commands: pgstash help
Log of scheduled backups: journalctl -u pgstash
Configuration: `+clean(a.over.path)+`
Version: `+clean(a.version), w-2)
}
