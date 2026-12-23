// Package ui is the terminal user interface. It shows what the other packages
// know and starts pgstash commands; it never takes or restores a backup itself.
package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ankasoft/pgstash/internal/job"
)

// Run shows the interface until the user quits.
func Run(ctx context.Context, configPath, version string) error {
	job.Clean() // a killed one may have left secrets behind
	a := newApp(ctx, &local{path: configPath, version: version}, version)
	_, err := tea.NewProgram(a, tea.WithContext(ctx)).Run()
	if err == nil && a.leave != "" {
		fmt.Println(a.leave)
	}
	if errors.Is(err, tea.ErrInterrupted) || ctx.Err() != nil {
		return nil
	}
	return err
}

// Smallest size that shows everything that matters.
const minWidth, minHeight = 60, 16

const refresh = 2 * time.Second

// screen is one page. The one on top of the stack is visible.
type screen interface {
	title() string
	// init is called when the screen is opened.
	init(a *app) tea.Cmd
	// update handles keys while the screen is visible, and answers to its own
	// questions at any time.
	update(a *app, msg tea.Msg) tea.Cmd
	view(a *app, width, height int) string
	keys(a *app) []hint
}

// hint is a line in the footer.
type hint struct{ key, does string }

// app is the whole program.
type app struct {
	ctx     context.Context
	be      backend
	version string
	now     func() time.Time

	stack         []screen
	width, height int
	flash         string // a message in the footer until the next key
	bad           bool   // it is about an error
	leave         string // printed after the end

	over  overview
	ready bool // over was filled in
	// stored is what storage held when we last looked, by server.
	stored map[string]*stored
}

type stored struct {
	list    *listing
	err     error
	loading bool
	tried   time.Time
}

func newApp(ctx context.Context, be backend, version string) *app {
	return &app{ctx: ctx, be: be, version: version, now: time.Now, width: 80, height: 24, stack: []screen{&statusScreen{}}, stored: map[string]*stored{}}
}

type (
	tickMsg     struct{}
	overviewMsg overview
	listMsg     struct {
		server string
		list   *listing
		err    error
	}
	failMsg struct{ err error }
	// answer is a message for one screen, wherever it is in the stack.
	answer struct {
		to  screen
		msg tea.Msg
	}
)

// ask runs f in the background and gives its result to a screen.
func (a *app) ask(to screen, f func() tea.Msg) tea.Cmd {
	return func() tea.Msg { return answer{to, f()} }
}

func (a *app) look() tea.Cmd { return func() tea.Msg { return overviewMsg(a.be.overview()) } }

func tick() tea.Cmd { return tea.Tick(refresh, func(time.Time) tea.Msg { return tickMsg{} }) }

func (a *app) Init() tea.Cmd { return tea.Batch(a.look(), tick()) }

func (a *app) top() screen { return a.stack[len(a.stack)-1] }

func (a *app) push(s screen) tea.Cmd {
	a.stack = append(a.stack, s)
	return s.init(a)
}

// replace opens a screen instead of the current one.
func (a *app) replace(s screen) tea.Cmd {
	a.stack = a.stack[:len(a.stack)-1]
	return a.push(s)
}

func (a *app) pop() {
	if len(a.stack) > 1 {
		a.stack = a.stack[:len(a.stack)-1]
	}
}

// home closes everything but the first screen.
func (a *app) home() { a.stack = a.stack[:1] }

func (a *app) say(text string) { a.flash, a.bad = text, false }

func (a *app) fail(err error) { a.flash, a.bad = err.Error(), true }

// load reads what storage holds for a server, unless that is happening already.
func (a *app) load(server string) tea.Cmd {
	st := a.stored[server]
	if st == nil {
		st = &stored{}
		a.stored[server] = st
	}
	if st.loading || a.over.cfg == nil {
		return nil
	}
	st.loading, st.tried = true, a.now()
	c := a.over.cfg
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
		defer cancel()
		l, err := a.be.list(ctx, c, server)
		return listMsg{server, l, err}
	}
}

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
		return a, nil
	case tickMsg:
		return a, tea.Batch(a.look(), tick(), a.top().update(a, msg))
	case overviewMsg:
		a.over, a.ready = overview(msg), true
		return a, a.background()
	case listMsg:
		st := a.stored[msg.server]
		st.loading, st.err = false, msg.err
		if msg.err == nil {
			st.list = msg.list
		}
		return a, nil
	case failMsg:
		a.fail(msg.err)
		return a, a.look()
	case answer:
		for _, s := range a.stack {
			if s == msg.to {
				return a, s.update(a, msg.msg)
			}
		}
		return a, nil
	case tea.KeyPressMsg:
		a.flash = ""
		if msg.String() == "ctrl+c" {
			return a, tea.Quit
		}
	}
	return a, a.top().update(a, msg)
}

// reload is how often storage is read again while nothing happens.
const reload = 10 * time.Minute

// background keeps the summary of storage on the first screen up to date.
func (a *app) background() tea.Cmd {
	var cmds []tea.Cmd
	for _, s := range a.over.servers {
		st := a.stored[s.name]
		if st == nil || a.now().Sub(st.tried) > reload || st.list != nil && !st.loading && a.newer(s, st) {
			cmds = append(cmds, a.load(s.name))
		}
	}
	return tea.Batch(cmds...)
}

// newer reports whether a backup was published since storage was read.
func (a *app) newer(s serverInfo, st *stored) bool {
	for _, b := range s.Last {
		if b.PublishedAt.After(st.tried) && a.now().Sub(st.tried) > 10*time.Second {
			return true
		}
	}
	return false
}

func (a *app) View() tea.View {
	v := tea.NewView(a.render())
	v.AltScreen = true
	v.WindowTitle = "pgstash"
	return v
}

func (a *app) render() string {
	w, h := a.width, a.height
	if w < minWidth || h < minHeight {
		return ansi.Truncate("pgstash needs a larger window", max(w, 1), "")
	}
	s := a.top()
	left := " " + bold.Render("pgstash")
	if t := s.title(); t != "" {
		left += faint.Render(" › " + clean(t))
	} else {
		left += faint.Render(" · " + clean(a.over.host))
	}
	head := spread(left, faint.Render(a.now().Format("15:04")+" "), w)
	rule := faint.Render(strings.Repeat("─", w))
	body := box(s.view(a, w-2, h-4), w-2, h-4)
	var foot string
	if a.flash != "" {
		st := good
		if a.bad {
			st = wrong
		}
		foot = " " + st.Render(clean(a.flash))
	} else {
		for _, k := range s.keys(a) {
			foot += " " + accent.Render(k.key) + " " + k.does + "  "
		}
	}
	return strings.Join([]string{head, rule, body, rule, ansi.Truncate(foot, w, "…")}, "\n")
}

var (
	bold   = lipgloss.NewStyle().Bold(true)
	faint  = lipgloss.NewStyle().Faint(true)
	accent = lipgloss.NewStyle().Foreground(lipgloss.Cyan).Bold(true)
	good   = lipgloss.NewStyle().Foreground(lipgloss.Green)
	warn   = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	wrong  = lipgloss.NewStyle().Foreground(lipgloss.Red)
)
