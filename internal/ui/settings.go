package ui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/schedule"
)

func everyField(v string) *field {
	return choiceField("every", "Every", v, "How often the changes are saved. It is also about how much you can lose. If hardly anything changes, a backup is small.",
		option{"15m", "15 minutes"}, option{"30m", "30 minutes"}, option{"1h", "hour"})
}

func hours() (out []option) {
	for h := range 24 {
		t := fmt.Sprintf("%02d:00", h)
		out = append(out, option{t, t})
	}
	return out
}

func nightField(v string) *field {
	return choiceField("night", "Night starts", v, "Daily and weekly full backups are taken after this time. A full backup is the only one that puts real load on the server.", hours()...)
}

func dumpField(v string) *field {
	return choiceField("dump", "pg_dump", v, "In addition to the backups above. It can restore single tables and move to another version. No other backup of this server is taken while it runs, so think twice with a large database.",
		option{schedule.DumpOff, "off"}, option{schedule.DumpDaily, "daily"}, option{schedule.DumpWeekly, "weekly"})
}

// settingsScreen changes the configuration file, one setting at a time.
type settingsScreen struct {
	server string
	form   *form
	old    map[string]string
	busy   bool
}

func number(from, to int) func(string) error {
	return func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < from || n > to {
			return fmt.Errorf("a number from %d to %d", from, to)
		}
		return nil
	}
}

func newSettings(a *app, server string) screen {
	s := &settingsScreen{server: server, old: map[string]string{}}
	c, err := a.over.cfg.Server(server)
	if err != nil {
		return s
	}
	days := func(id, label string, v int, help string) *field {
		f := textField(id, label, strconv.Itoa(v), "Days. "+help+" One day is added. A backup that others need stays longer, and the newest of each kind is never deleted.")
		f.check = number(1, 3650)
		return f
	}
	cpus := textField("cpus", "Processors", strconv.FormatFloat(c.CPUs, 'f', -1, 64), "How much processor time the backup programs may use. It limits the containers they run in, not PostgreSQL itself.")
	cpus.check = func(v string) error {
		if f, err := strconv.ParseFloat(v, 64); err != nil || f <= 0 || f > 64 {
			return errors.New("a number such as 0.5 or 1")
		}
		return nil
	}
	cpus.hidden = func() bool { return c.DockerContainer == "" }
	dumpAt := choiceField("dump_at", "pg_dump at", c.DumpAt, "", hours()...)
	var weekdays []option
	for _, d := range []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"} {
		weekdays = append(weekdays, option{d, d})
	}
	f := newForm(
		everyField(c.Every), nightField(c.Night),
		choiceField("full_day", "Full backup on", strings.ToLower(c.FullDay), "The weekly full backup is taken in the night of this day.", weekdays...),
		dumpField(c.Dump), dumpAt,
		choiceField("compression", "Compression", c.Compression, "zstd:1 is a good balance. lz4 needs less processor time and more space; higher levels are the opposite. The next backup uses it.",
			option{"zstd:1", "zstd:1 (recommended)"}, option{"zstd:3", "zstd:3"}, option{"zstd:6", "zstd:6"}, option{"zstd:9", "zstd:9"}, option{"lz4", "lz4"}, option{"gzip:6", "gzip:6"}, option{"none", "none"}),
		choiceField("max_rate", "Read limit", c.MaxRate, "The most data that is read per second. A low limit keeps the database fast during a full backup, which then takes longer: 100 GB at 25 MB/s need more than an hour. Small backups go on meanwhile. Changes that are written then (WAL) don't count.",
			option{"10M", "10 MB/s"}, option{"25M", "25 MB/s (recommended)"}, option{"50M", "50 MB/s"}, option{"100M", "100 MB/s"}, option{"200M", "200 MB/s"}, option{config.NoLimit, "none"}),
		cpus,
		days("keep_full", "Keep full", c.KeepFull, "Weekly full backups."),
		days("keep_daily", "Keep daily", c.KeepDaily, "One per day."),
		days("keep_hourly4", "Keep 4-hourly", c.KeepHourly4, "One every 4 hours."),
		days("keep_frequent", "Keep frequent", c.KeepFrequent, "The small ones in between."),
		days("keep_dump", "Keep pg_dump", c.KeepDump, "Dumps."),
		buttonField("save", "Save changes"),
	)
	dumpAt.hidden = func() bool { return f.value("dump") == schedule.DumpOff }
	s.form = f
	for _, x := range f.fields {
		s.old[x.id] = x.value()
	}
	return s
}

func (s *settingsScreen) title() string     { return s.server + " › Settings" }
func (s *settingsScreen) init(*app) tea.Cmd { return nil }

func (s *settingsScreen) keys(a *app) []hint {
	timer := "schedule off"
	if a.over.timer == timerOff {
		timer = "schedule on"
	}
	ks := []hint{{"^s", "save"}, {"^t", "tests"}, {"^n", "alerts"}}
	if a.over.timer != timerUnknown {
		ks = append(ks, hint{"^o", timer})
	}
	return append(ks, hint{"^a", "add server"}, hint{"esc", "back"})
}

// changes returns the settings that differ from the file.
func (s *settingsScreen) changes() (out []config.Change, text []string) {
	for _, f := range s.form.fields {
		v := f.value()
		if f.button || v == s.old[f.id] {
			continue
		}
		var x any = v
		if strings.HasPrefix(f.id, "keep_") {
			x, _ = strconv.Atoi(v)
		} else if f.id == "cpus" {
			x, _ = strconv.ParseFloat(v, 64)
		}
		out = append(out, config.Change{Server: s.server, Key: f.id, Value: x})
		show := func(v string) string {
			if v == "" {
				return "none"
			}
			return v
		}
		text = append(text, fmt.Sprintf("  %s  %s → %s", pad(f.label, 15), show(s.old[f.id]), show(v)))
	}
	return out, text
}

type savedMsg struct {
	err    error
	result string
}

func (s *settingsScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case savedMsg:
		s.busy = false
		if msg.err != nil {
			a.fail(msg.err)
			return a.look()
		}
		if s.form != nil {
			for _, x := range s.form.fields {
				s.old[x.id] = x.value()
			}
		}
		a.say(msg.result)
		return a.look()
	case tea.KeyPressMsg:
		if s.busy {
			return nil
		}
		switch msg.String() {
		case "esc":
			if s.form != nil {
				if c, text := s.changes(); len(c) > 0 {
					return a.push(&question{name: s.title(), text: "These changes are not saved:\n\n" + strings.Join(text, "\n") + "\n\nThrow them away?", yes: "yes, throw them away", then: func(a *app) tea.Cmd { a.pop(); return nil }})
				}
			}
			a.pop()
			return nil
		case "ctrl+s":
			return s.save(a)
		case "ctrl+t":
			return a.push(&testScreen{server: s.server})
		case "ctrl+n":
			return a.push(newAlerts(a))
		case "ctrl+a":
			return a.push(newSetup(a))
		case "ctrl+o":
			return s.toggle(a)
		}
	}
	if s.form == nil || s.busy {
		return nil
	}
	pressed, cmd := s.form.update(msg)
	if pressed == "save" {
		return s.save(a)
	}
	return cmd
}

func (s *settingsScreen) toggle(a *app) tea.Cmd {
	if a.over.timer == timerUnknown {
		return nil
	}
	on := a.over.timer == timerOff
	do := func(a *app) tea.Cmd {
		s.busy = true
		return a.ask(s, func() tea.Msg {
			ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
			defer cancel()
			text := "Scheduled backups are off."
			if on {
				text = "Scheduled backups are on."
			}
			return savedMsg{a.be.schedule(ctx, on), text}
		})
	}
	if on {
		return do(a)
	}
	return a.push(&question{name: s.title(), text: "Switch off scheduled backups of all servers on this machine? Nothing is backed up, and nobody is told about it, until you switch them on again.", yes: "yes, switch off", then: do})
}

func (s *settingsScreen) save(a *app) tea.Cmd {
	if s.form == nil || !s.form.valid() {
		return nil
	}
	c, text := s.changes()
	if len(c) == 0 {
		a.say("Nothing has changed.")
		return nil
	}
	q := strings.Join(text, "\n")
	next := *a.over.cfg
	if srv, err := next.Server(s.server); err == nil {
		now, was := *srv, *srv
		locks := false
		for _, x := range c {
			if n, ok := x.Value.(int); ok {
				locks = true
				switch x.Key {
				case "keep_full":
					now.KeepFull = n
				case "keep_daily":
					now.KeepDaily = n
				case "keep_hourly4":
					now.KeepHourly4 = n
				case "keep_frequent":
					now.KeepFrequent = n
				case "keep_dump":
					now.KeepDump = n
				}
			}
			if x.Key == "dump" {
				now.Dump = x.Value.(string)
				if was.Dump == schedule.DumpOff {
					q += "\n\nThe role " + clean(srv.DumpUser) + " needs the right to read everything:\n  grant pg_read_all_data to " + clean(srv.DumpUser) + ";\nPress ^t afterwards to test it."
				}
			}
		}
		if locks {
			if st := a.stored[s.server]; st != nil && st.list != nil {
				n0, _ := expiring(st.list, was.Retention())
				if n, b := expiring(st.list, now.Retention()); n > n0 {
					q += fmt.Sprintf("\n\nThe next cleanup will delete %s with %s, instead of %d.", plural(n, "backup"), fsutil.Size(b), n0)
				}
			}
			q += "\n\n" + lockTable(&next, &now, 76) + "\n\nA rule that lasts longer keeps pgstash from deleting old backups. If the prefix\nis shared with other servers, use the longest time that any of them needs."
		}
	}
	return a.push(&question{name: s.title(), text: q + "\n\nSave this?", yes: "yes, save", then: func(a *app) tea.Cmd {
		s.busy = true
		return a.ask(s, func() tea.Msg { return savedMsg{a.be.edit(c), "Saved. The next backup uses it."} })
	}})
}

func (s *settingsScreen) view(a *app, w, h int) string {
	if s.form == nil {
		return "\nThis server is no longer in the configuration."
	}
	timer := ""
	switch a.over.timer {
	case timerOn:
		timer = good.Render("● scheduled backups are on")
	case timerOff:
		timer = warn.Render("■ scheduled backups are off")
	default:
		timer = faint.Render("this machine has no systemd: cron has to start \"pgstash run\"")
	}
	return "\n" + timer + "\n\n" + s.form.view(w, h-3)
}

// testScreen runs all checks.
type testScreen struct {
	server  string
	results []check.Result
	news    chan check.Result
	running bool
	err     error
}

func (s *testScreen) title() string { return s.server + " › Tests" }

func (s *testScreen) init(a *app) tea.Cmd { return s.run(a, check.Options{Server: s.server}) }

func (s *testScreen) run(a *app, o check.Options) tea.Cmd {
	s.results, s.err, s.running = nil, nil, true
	news := make(chan check.Result, 16)
	s.news = news
	return tea.Batch(s.listen(), a.ask(s, func() tea.Msg {
		ctx, cancel := context.WithTimeout(a.ctx, 3*time.Minute)
		defer cancel()
		err := a.be.check(ctx, o, func(r check.Result) { news <- r })
		close(news)
		return appliedMsg{err}
	}))
}

func (s *testScreen) listen() tea.Cmd {
	news := s.news
	return func() tea.Msg {
		if r, ok := <-news; ok {
			return answer{s, resultMsg(r)}
		}
		return nil
	}
}

func (s *testScreen) keys(*app) []hint {
	if s.running {
		return []hint{{"esc", "back"}}
	}
	return []hint{{"enter", "again"}, {"n", "send a test message"}, {"l", "test the bucket locks"}, {"esc", "back"}}
}

func (s *testScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case resultMsg:
		s.results = append(s.results, check.Result(msg))
		return s.listen()
	case appliedMsg:
		s.running, s.err = false, msg.err
	case tea.KeyPressMsg:
		if k := msg.String(); k == "esc" || k == "q" {
			a.pop()
		} else if s.running {
			return nil
		} else if k == "enter" {
			return s.init(a)
		} else if k == "n" {
			return s.run(a, check.Options{Server: s.server, Notify: true})
		} else if k == "l" {
			return a.push(&question{name: s.title(), text: "This writes a tiny object for each kind of backup and tries to delete it. Where a lock works, the object stays until the lock ends. pgstash removes it later.", yes: "yes, test the locks", then: func(a *app) tea.Cmd {
				return s.run(a, check.Options{Server: s.server, Locks: true})
			}})
		}
	}
	return nil
}

func (s *testScreen) view(a *app, w, _ int) string {
	out := []string{""}
	for _, r := range s.results {
		out = append(out, resultLine(r, w))
	}
	if s.err != nil {
		out = append(out, wrong.Render(wrap(clean(s.err.Error()), w-2)))
	}
	if s.running {
		out = append(out, "", "Testing...")
	}
	return strings.Join(out, "\n")
}

// alertsScreen sets up notifications.
type alertsScreen struct {
	form *form
	busy bool
}

func newAlerts(a *app) screen {
	n := a.over.cfg.Notify
	how := choiceField("how", "Send with", "telegram", "Problems are reported when they start, once a day while they last, and when they are solved. A machine that is down can't report anything; for that, set ping_url in the configuration file.",
		option{"telegram", "Telegram"}, option{"webhook", "webhook"})
	if n.WebhookURLFile != "" && n.TelegramTokenFile == "" {
		how.at = 1
	}
	need := func(what string, old bool) func(string) error {
		return func(v string) error {
			if v == "" && !old {
				return errors.New(what + " is needed")
			}
			return nil
		}
	}
	keep := func(set bool) string {
		if set {
			return " One is saved already; leave this empty to keep it."
		}
		return ""
	}
	token := secretField("token", "Bot token", "Create a bot with @BotFather in Telegram and copy its token."+keep(n.TelegramTokenFile != ""))
	token.check = need("the token", n.TelegramTokenFile != "")
	chat := textField("chat", "Chat ID", n.TelegramChatID, "Write something to your bot first. @userinfobot tells you your ID. The ID of a group begins with a minus sign.")
	chat.check = need("the chat ID", false)
	url := secretField("url", "Address", "It receives a POST request with JSON: server, host, status, text and time."+keep(n.WebhookURLFile != ""))
	url.check = func(v string) error {
		if v != "" && !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://") {
			return errors.New("the address must start with https://")
		}
		return need("the address", n.WebhookURLFile != "")(v)
	}
	token.hidden = func() bool { return how.value() != "telegram" }
	chat.hidden = token.hidden
	url.hidden = func() bool { return how.value() != "webhook" }
	return &alertsScreen{form: newForm(how, token, chat, url, buttonField("save", "Save and send a test message"))}
}

func (s *alertsScreen) title() string     { return "Alerts" }
func (s *alertsScreen) init(*app) tea.Cmd { return nil }
func (s *alertsScreen) keys(*app) []hint {
	return []hint{{"↑↓", "move"}, {"←→", "change"}, {"enter", "next"}, {"esc", "back"}}
}

func (s *alertsScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case savedMsg:
		s.busy = false
		if msg.err != nil {
			a.fail(msg.err)
			return nil
		}
		a.pop()
		a.say(msg.result)
		return a.look()
	case tea.KeyPressMsg:
		if msg.String() == "esc" {
			a.pop()
			return nil
		}
	}
	if s.busy {
		return nil
	}
	pressed, cmd := s.form.update(msg)
	if pressed != "save" || !s.form.valid() {
		return cmd
	}
	s.busy = true
	f := s.form
	return a.ask(s, func() tea.Msg {
		var c []config.Change
		secret := func(id, file, key string) error {
			if f.value(id) == "" {
				return nil
			}
			p, err := a.be.saveSecret(file, f.value(id))
			c = append(c, config.Change{Section: "notify", Key: key, Value: p})
			return err
		}
		var err error
		if f.value("how") == "telegram" {
			err = secret("token", "telegram-token", "telegram_token_file")
			c = append(c, config.Change{Section: "notify", Key: "telegram_chat_id", Value: f.value("chat")})
		} else {
			err = secret("url", "webhook-url", "webhook_url_file")
		}
		if err == nil {
			err = a.be.edit(c)
		}
		if err != nil {
			return savedMsg{err: err}
		}
		ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
		defer cancel()
		if err := a.be.testAlert(ctx); err != nil {
			return savedMsg{err: fmt.Errorf("saved, but the test message failed: %w", err)}
		}
		return savedMsg{result: "Saved, and a test message was sent."}
	})
}

func (s *alertsScreen) view(_ *app, w, h int) string {
	if s.busy {
		return "\nSaving, and sending a test message..."
	}
	return "\n" + s.form.view(w, h-1)
}
