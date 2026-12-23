package ui

import (
	"log/slog"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/ankasoft/pgstash/internal/job"
	"github.com/ankasoft/pgstash/internal/restore"
)

// jobsScreen lists the jobs of the last days.
type jobsScreen struct{ at int }

func (s *jobsScreen) title() string     { return "Jobs" }
func (s *jobsScreen) init(*app) tea.Cmd { return nil }
func (s *jobsScreen) keys(*app) []hint  { return []hint{{"enter", "show"}, {"esc", "back"}} }

func (s *jobsScreen) update(a *app, msg tea.Msg) tea.Cmd {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc", "q":
			a.pop()
		case "up", "k":
			s.at = max(0, s.at-1)
		case "down", "j":
			s.at = min(max(len(a.over.jobs)-1, 0), s.at+1)
		case "enter":
			if s.at < len(a.over.jobs) {
				return a.push(&jobScreen{id: a.over.jobs[s.at].ID})
			}
		}
	}
	return nil
}

func stateText(s string) string {
	switch s {
	case job.Done:
		return good.Render("● done")
	case job.Failed, job.Died:
		return wrong.Render("▲ " + s)
	case job.Cancelled:
		return faint.Render("■ " + s)
	}
	return warn.Render("◌ " + s)
}

func (s *jobsScreen) view(a *app, w, h int) string {
	out := []string{""}
	from, to := window(len(a.over.jobs), s.at, h-1)
	for i, j := range a.over.jobs[from:to] {
		l := pad(moment(j.Created, a.now()), 14) + pad(clean(j.Title), max(20, w-32))
		if from+i == s.at {
			l = accent.Render("› ") + bold.Render(l)
		} else {
			l = "  " + l
		}
		out = append(out, l+" "+stateText(j.State))
	}
	return strings.Join(out, "\n")
}

// jobScreen follows one job. The job doesn't need it.
type jobScreen struct {
	id    string
	info  job.Info
	lines []job.Line
	err   error
	read  bool
	up    int  // lines scrolled back from the end
	shown bool // the result has been on the screen
}

type jobMsg struct {
	info  job.Info
	lines []job.Line
	err   error
}

func (s *jobScreen) title() string {
	if s.info.Title != "" {
		return s.info.Title
	}
	return "Job"
}

func (s *jobScreen) init(a *app) tea.Cmd {
	return a.ask(s, func() tea.Msg {
		i, l, err := a.be.job(s.id)
		return jobMsg{i, l, err}
	})
}

func (s *jobScreen) keys(*app) []hint {
	ks := []hint{{"↑↓", "scroll"}}
	if s.info.Active() {
		return append(ks, hint{"c", "cancel it"}, hint{"esc", "back, it goes on"})
	}
	if s.result() != "" {
		ks = append(ks, hint{"p", "leave and print this, to copy it"})
	}
	return append(ks, hint{"esc", "back"})
}

// result is what the command printed for people.
func (s *jobScreen) result() string {
	var out []string
	for _, l := range s.lines {
		if l.Attrs == nil {
			out = append(out, cleanLines(l.Text)...)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func (s *jobScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case jobMsg:
		s.info, s.lines, s.err, s.read = msg.info, msg.lines, msg.err, true
	case tickMsg:
		if !s.read || s.info.Active() {
			return s.init(a)
		}
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "q":
			a.pop()
		case "up", "k":
			s.up++
		case "down", "j":
			s.up--
		case "pgup":
			s.up += 10
		case "pgdown":
			s.up -= 10
		case "end":
			s.up = 0
		case "p":
			if a.leave = s.result(); a.leave != "" && !s.info.Active() {
				return tea.Quit
			}
		case "c":
			if s.info.Active() {
				return a.push(&question{name: s.title(), text: "Stop this job? What it has downloaded so far is deleted.", yes: "yes, stop it", then: func(a *app) tea.Cmd {
					if err := a.be.cancel(s.id); err != nil {
						a.fail(err)
					}
					return nil
				}})
			}
		}
		s.up = max(s.up, 0)
	}
	return nil
}

func (s *jobScreen) view(a *app, w, h int) string {
	if s.err != nil {
		return "\n" + wrong.Render(wrap(clean(s.err.Error()), w-2))
	}
	if !s.read {
		return ""
	}
	end := s.info.Ended
	if end.IsZero() {
		end = a.now()
	}
	head := []string{"", stateText(s.info.State) + faint.Render("  started "+moment(s.info.Created, a.now())+", "+duration(end.Sub(s.info.Created)))}
	var body []string
	var progress *job.Line
	result := -1 // where it starts
	for i, l := range s.lines {
		if l.Attrs == nil { // the result, for people
			if result < 0 {
				result = len(body)
			}
			for _, l := range cleanLines(l.Text) {
				body = append(body, strings.Split(wrap(l, w-2), "\n")...)
			}
			continue
		}
		if l.Text == restore.ProgressMessage {
			progress = &s.lines[i]
			continue
		}
		t := faint.Render(l.Time.Local().Format("15:04:05")+" ") + clean(l.Text)
		for _, k := range []string{"id", "part", "size", "parts", "database", "image", "error", "message"} {
			if v, ok := l.Attrs[k].(string); ok {
				t += faint.Render("  " + k + " " + clean(v))
			}
		}
		if l.Level >= slog.LevelWarn {
			t = warn.Render("! ") + t
		}
		body = append(body, strings.Split(wrap(t, w-2), "\n")...)
	}
	if progress != nil && s.info.Active() {
		n, _ := progress.Attrs["bytes"].(float64)
		total, _ := progress.Attrs["total"].(float64)
		sofar, _ := progress.Attrs["so_far"].(string)
		of, _ := progress.Attrs["of"].(string)
		if total > 0 {
			head = append(head, "", good.Render(bar(n/total, 30))+clean("  "+sofar+" of "+of+" downloaded"))
		}
	}
	if s.info.Error != "" && s.info.State != job.Cancelled {
		body = append(body, "")
		for _, l := range cleanLines(s.info.Error) {
			for _, x := range strings.Split(wrap(l, w-2), "\n") {
				body = append(body, wrong.Render(x))
			}
		}
	}
	if s.info.State == job.Died {
		body = append(body, "", wrong.Render("It ended without a result: it was killed, or the machine was restarted."), "Nothing was restored. Start it again.")
	}
	head = append(head, "")
	room := max(h-len(head), 1)
	if !s.shown && !s.info.Active() && result >= 0 { // start reading at its top
		s.shown, s.up = true, max(len(body)-room-result, 0)
	}
	s.up = min(s.up, max(len(body)-room, 0))
	from := max(len(body)-room-s.up, 0)
	return strings.Join(append(head, body[from:min(from+room, len(body))]...), "\n")
}
