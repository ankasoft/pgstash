package ui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/restore"
)

// listScreen shows the backups of a server that are in storage.
type listScreen struct {
	server  string
	cfg     *config.Config
	restore bool // enter restores

	list *listing
	err  error
	kind int // index into kinds
	at   int
}

var kinds = []string{"all", "physical", "pg_dump"}

func (s *listScreen) title() string {
	if s.restore {
		return s.server + " › Restore: pick a point in time"
	}
	return s.server + " › Backups"
}

func (s *listScreen) init(a *app) tea.Cmd {
	s.list, s.err = nil, nil
	return a.ask(s, func() tea.Msg {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Minute)
		defer cancel()
		l, err := a.be.list(ctx, s.cfg, s.server)
		return listMsg{s.server, l, err}
	})
}

func (s *listScreen) keys(*app) []hint {
	ks := []hint{{"enter", "details"}, {"r", "restore"}}
	if s.restore {
		ks = []hint{{"enter", "restore this"}, {"d", "details"}}
	}
	return append(ks, hint{"tab", "filter"}, hint{"R", "read again"}, hint{"esc", "back"})
}

// shown returns the backups that match the filter, newest first.
func (s *listScreen) shown() []*repo.Manifest {
	if s.list == nil {
		return nil
	}
	var out []*repo.Manifest
	for _, m := range slices.Backward(s.list.usable) {
		if s.kind == 0 || (s.kind == 2) == (m.Class == repo.ClassDump) {
			out = append(out, m)
		}
	}
	return out
}

func (s *listScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case listMsg:
		s.list, s.err = msg.list, msg.err
		// A physical backup is the normal way to restore.
		if i := slices.IndexFunc(s.shown(), func(m *repo.Manifest) bool { return m.Class != repo.ClassDump }); s.restore && i >= 0 {
			s.at = i
		}
	case tea.KeyPressMsg:
		ms := s.shown()
		k := msg.String()
		switch k {
		case "esc", "q":
			a.pop()
		case "up", "k":
			s.at--
		case "down", "j":
			s.at++
		case "pgup":
			s.at -= 10
		case "pgdown":
			s.at += 10
		case "home":
			s.at = 0
		case "end":
			s.at = len(ms)
		case "tab":
			s.kind, s.at = (s.kind+1)%len(kinds), 0
		case "R":
			return s.init(a)
		}
		s.at = min(max(s.at, 0), max(len(s.shown())-1, 0))
		if s.at >= len(ms) {
			return nil
		}
		switch {
		case k == "r", k == "enter" && s.restore:
			return a.push(newRestore(a, s.cfg, s.list, ms[s.at]))
		case k == "enter", k == "d":
			return a.push(&detailScreen{cfg: s.cfg, list: s.list, m: ms[s.at]})
		}
	}
	return nil
}

func (s *listScreen) view(a *app, w, h int) string {
	switch {
	case s.err != nil:
		return "\nStorage could not be read:\n\n" + wrong.Render(wrap(clean(s.err.Error()), w-2))
	case s.list == nil:
		return "\nReading storage..."
	}
	var tabs []string
	for i, k := range kinds {
		if i == s.kind {
			tabs = append(tabs, accent.Render("["+k+"]"))
		} else {
			tabs = append(tabs, faint.Render(" "+k+" "))
		}
	}
	zone, _ := a.now().Local().Zone()
	head := []string{spread(strings.Join(tabs, " "), faint.Render("times are "+zone), w-1)}
	for i, b := range s.list.bad {
		if i == 3 {
			head = append(head, wrong.Render(fmt.Sprintf("  and %d more", len(s.list.bad)-3)))
			break
		}
		head = append(head, wrong.Render("▲ can't be used: "+clean(b.Key)+": "+clean(b.Err.Error())))
	}
	ms := s.shown()
	if len(ms) == 0 {
		return strings.Join(append(head, "", "There are no backups here."), "\n")
	}
	var lines []string
	at, day := 0, ""
	for i, m := range ms {
		p := pointOf(m)
		if d := dayName(p, a.now()); d != day {
			day = d
			lines = append(lines, faint.Render(d))
		}
		l := "  " + pad(p.Local().Format("15:04"), 8) + pad(classNames[m.Class], 11) + pad(fsutil.Size(m.StoredBytes()), 11)
		if n := len(m.Ancestors); n > 0 {
			l += faint.Render("needs " + plural(n, "other"))
		}
		if i == s.at {
			l, at = accent.Render("›")+bold.Render(l), len(lines)
		} else {
			l = " " + l
		}
		lines = append(lines, l)
	}
	from, to := window(len(lines), at, h-len(head)-1)
	return strings.Join(append(append(head, ""), lines[from:to]...), "\n")
}

// detailScreen shows one backup.
type detailScreen struct {
	cfg  *config.Config
	list *listing
	m    *repo.Manifest
}

func (s *detailScreen) title() string     { return s.m.Server + " › " + s.m.ID }
func (s *detailScreen) init(*app) tea.Cmd { return nil }
func (s *detailScreen) keys(*app) []hint  { return []hint{{"r", "restore"}, {"esc", "back"}} }

func (s *detailScreen) update(a *app, msg tea.Msg) tea.Cmd {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc", "q":
			a.pop()
		case "r":
			return a.push(newRestore(a, s.cfg, s.list, s.m))
		}
	}
	return nil
}

const full = "2 Jan 2006 15:04:05 MST"

func (s *detailScreen) view(a *app, w, _ int) string {
	m := s.m
	var out []string
	add := func(label, format string, v ...any) {
		out = append(out, faint.Render(pad(label, 16))+clean(fmt.Sprintf(format, v...)))
	}
	out = append(out, "")
	if m.Class == repo.ClassDump {
		add("Kind", "pg_dump of all databases")
		add("As of", "%s, or a little later for the databases dumped last", m.StartedAt.Local().Format(full))
	} else {
		add("Kind", "%s, physical", classNames[m.Class])
		add("Restores to", "%s", m.EndedAt.Local().Format(full))
		add("Started", "%s", m.StartedAt.Local().Format(full))
	}
	add("In storage", "%s", m.UploadedAt.Local().Format(full))
	add("Size", "%s", fsutil.Size(m.StoredBytes()))
	pg := m.Postgres
	add("PostgreSQL", "%s on %s", pg.Version, pg.Arch)
	if pg.Image != "" {
		add("Docker image", "%s", pg.Image)
	}
	add("Opens with", "%s", strings.Join(m.Encryption.Recipients, ", "))
	chain, err := repo.Chain(s.list.usable, m)
	if err != nil {
		out = append(out, "", wrong.Render(wrap(clean(err.Error()), w-2)))
		return strings.Join(out, "\n")
	}
	if len(chain) > 1 {
		out = append(out, "", faint.Render("A restore needs these backups. pgstash finds and combines them:"))
		for _, c := range chain {
			out = append(out, fmt.Sprintf("  %s%s%s", pad(pointOf(c).Local().Format("2 Jan 15:04"), 15), pad(classNames[c.Class], 11), fsutil.Size(c.StoredBytes())))
		}
	}
	out = append(out, "", summary(chain))
	return strings.Join(out, "\n")
}

func summary(chain []*repo.Manifest) string {
	var n int64
	for _, m := range chain {
		n += m.StoredBytes()
	}
	t := "Download: " + fsutil.Size(n)
	if need, err := restore.Need(chain); err == nil {
		t += "   Disk space needed: about " + fsutil.Size(need)
	}
	return t
}

// backupScreen asks which backup to take now.
type backupScreen struct {
	server string
	at     int
}

func (s *backupScreen) title() string     { return s.server + " › Back up now" }
func (s *backupScreen) init(*app) tea.Cmd { return nil }
func (s *backupScreen) keys(*app) []hint {
	return []hint{{"enter", "back up"}, {"↑↓", "choose"}, {"esc", "back"}}
}

func (s *backupScreen) info(a *app) *serverInfo {
	for i := range a.over.servers {
		if a.over.servers[i].name == s.server {
			return &a.over.servers[i]
		}
	}
	return &serverInfo{}
}

var takes = []struct{ class, name, text string }{
	{repo.ClassFrequent, "What changed since the last backup", "Small and quick. Hardly any load."},
	{repo.ClassFull, "Everything (full backup)", "Reads the whole server. This is the only physical backup that puts real load on it. Small backups wait while it is being read, and go on while it uploads."},
	{repo.ClassDump, "pg_dump of all databases", "Reads all data through SQL and holds back VACUUM as long as it runs. No other backup of this server is taken meanwhile. The user needs the right to read everything."},
}

func (s *backupScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case error:
		a.fail(msg)
		return nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "q":
			a.pop()
		case "up", "k":
			s.at = max(0, s.at-1)
		case "down", "j":
			s.at = min(len(takes)-1, s.at+1)
		case "enter":
			return s.start(a)
		}
	}
	return nil
}

func (s *backupScreen) start(a *app) tea.Cmd {
	t, x := takes[s.at], s.info(a)
	if _, ok := x.Last[repo.ClassFull]; !ok && t.class == repo.ClassFrequent {
		a.fail(fmt.Errorf("there is no full backup yet, so take that one first"))
		return nil
	}
	if len(x.Running) > 0 && t.class != repo.ClassFrequent {
		a.fail(fmt.Errorf("a backup of this server is running. Wait until it is done"))
		return nil
	}
	send := func(a *app) tea.Cmd {
		a.home()
		a.say("Requested. It starts within a minute, or after a backup that is being read now.")
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
			defer cancel()
			if err := a.be.ask(ctx, s.server, t.class); err != nil {
				return failMsg{err}
			}
			return overviewMsg(a.be.overview())
		}
	}
	if t.class == repo.ClassFrequent {
		return send(a)
	}
	text := t.text
	if b, ok := x.Last[t.class]; ok {
		text += fmt.Sprintf("\n\nThe last one took %s, with %s to upload.", duration(b.PublishedAt.Sub(b.StartedAt)), fsutil.Size(b.Bytes))
	}
	return a.push(&question{name: s.server + " › " + t.name, text: text + "\n\nStart it now?", yes: "yes, start now", then: send})
}

func (s *backupScreen) view(a *app, w, _ int) string {
	var out []string
	for i, t := range takes {
		mark, name := "  ", t.name
		if i == s.at {
			mark, name = accent.Render("› "), bold.Render(name)
		}
		out = append(out, "", mark+name)
		for _, l := range strings.Split(wrap(t.text, w-6), "\n") {
			out = append(out, "    "+faint.Render(l))
		}
	}
	return strings.Join(out, "\n")
}
