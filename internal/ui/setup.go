package ui

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"filippo.io/age"

	tea "charm.land/bubbletea/v2"

	"github.com/ankasoft/pgstash/internal/check"
	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/crypt"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/schedule"
	pgsetup "github.com/ankasoft/pgstash/internal/setup"
)

// Pages of the setup.
const (
	pageServer = iota
	pageAccount
	pageStorage
	pageKeys
	pageNewKey
	pageReview
	pageApply
)

// setupScreen asks for everything first. Nothing on this machine or in PostgreSQL
// changes before the last page.
type setupScreen struct {
	page  int
	fresh bool
	base  *config.Config // what there is already, if not fresh
	busy  string         // what we are waiting for

	found   []pgsetup.Server
	at      int
	info    *pgsetup.Info
	infoErr error

	account, storage, recipients, back *form
	taken                              []string // names that have backups in storage
	made                               []*age.X25519Identity
	key                                int // the one that is shown

	plan    *setupPlan
	results []check.Result
	news    chan check.Result
	done    bool
	err     error // why the last try failed
}

func newSetup(a *app) screen {
	s := &setupScreen{fresh: a.over.cfg == nil, base: a.over.cfg}
	s.storage = newForm(append(storageFields(), buttonField("go", "Test and continue"))...)
	pub := func(optional bool) func(string) error {
		return func(v string) error {
			if v == "" && optional {
				return nil
			}
			_, err := crypt.ParseRecipients([]string{v})
			return err
		}
	}
	how := choiceField("how", "Keys", "own", "Backups are encrypted with public keys. The private keys are needed only for a restore, and should never be on this server: whoever breaks in could read all backups.",
		option{"own", "I created them on another computer (safest)"}, option{"make", "create them now and show them once"})
	k1 := textField("k1", "Public key", "", "Run \"pgstash keygen key.txt\" or \"age-keygen -o key.txt\" on another computer, and copy the public key (age1...) here.")
	k1.check = pub(false)
	k2 := textField("k2", "Recovery key", "", "Optional, but a good idea: the public key of a second pair that you keep in another place. Either private key opens the backups.")
	k2.check = pub(true)
	own := func() bool { return how.value() != "own" }
	k1.hidden, k2.hidden = own, own
	s.recipients = newForm(how, k1, k2, buttonField("go", "Continue"))
	return s
}

func (s *setupScreen) title() string { return "Setup" }

func (s *setupScreen) init(a *app) tea.Cmd {
	s.busy = "Looking for PostgreSQL servers..."
	return a.ask(s, func() tea.Msg { return a.be.find(a.ctx) })
}

type (
	infoMsg struct {
		server pgsetup.Server
		info   *pgsetup.Info
		err    error
	}
	resultMsg  check.Result
	appliedMsg struct{ err error }
)

var notName = regexp.MustCompile(`[^a-z0-9_-]+`)

// buildAccount prepares the page about the server that was picked.
func (s *setupScreen) buildAccount() {
	srv := s.found[s.at]
	name := strings.Trim(notName.ReplaceAllString(strings.ToLower(srv.Container), "-"), "-_")
	if name == "" {
		name = "main"
	}
	n := textField("name", "Name", name, "What this server is called in pgstash and in storage. It can't be changed later.")
	n.check = func(v string) error {
		if !repo.ValidServerName(v) {
			return errors.New("use lower-case letters, digits, - and _")
		}
		if s.base != nil {
			if _, err := s.base.Server(v); err == nil {
				return errors.New("this name is taken")
			}
		}
		return nil
	}
	role := textField("role", "Role", pgsetup.Role, "The account that pgstash connects as. Create it with the statements above.")
	pass := secretField("pass", "Password", "The password of that role.")
	pass.check = func(v string) error {
		if v == "" && s.info == nil {
			return errors.New("the password is needed")
		}
		return nil
	}
	role.hidden = func() bool { return s.info != nil }
	pass.hidden = role.hidden
	s.account = newForm(n, role, pass, everyField("30m"), nightField("03:00"), dumpField(schedule.DumpOff), buttonField("go", "Continue"))
}

func (s *setupScreen) esc(a *app) {
	switch s.page {
	case pageServer:
		a.pop()
	case pageAccount:
		s.page = pageServer
	case pageStorage:
		s.page = pageAccount
	case pageKeys:
		s.page = pageStorage
	case pageNewKey:
		s.page, s.made = pageKeys, nil
	case pageReview:
		s.page = pageKeys
		if !s.fresh {
			s.page = pageAccount
		}
	case pageApply:
		if s.done || s.plan.written { // only the timer is missing, the settings can change that
			a.home()
		} else {
			s.page = pageReview
		}
	}
}

func (s *setupScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case []pgsetup.Server:
		s.busy, s.found = "", msg
		return nil
	case infoMsg:
		s.busy, s.info, s.infoErr = "", msg.info, msg.err
		s.found[s.at] = msg.server
		if msg.info != nil {
			if err := msg.info.Problem(); err != nil {
				a.fail(err)
				return nil
			}
		}
		s.buildAccount()
		s.page = pageAccount
		return nil
	case namesMsg:
		s.busy = ""
		if msg.err != nil {
			a.fail(msg.err)
			return nil
		}
		s.taken, s.page = msg.names, pageKeys
		if !s.fresh {
			s.review()
		}
		return nil
	case resultMsg:
		s.results = append(s.results, check.Result(msg))
		return s.listen(a)
	case appliedMsg:
		s.busy, s.done, s.err = "", msg.err == nil, msg.err
		return a.look()
	}
	k, isKey := msg.(tea.KeyPressMsg)
	if s.busy != "" {
		if isKey && k.String() == "esc" && s.page == pageServer {
			a.pop()
		}
		return nil
	}
	if isKey && k.String() == "esc" {
		s.esc(a)
		return nil
	}
	switch s.page {
	case pageServer:
		return s.updateServer(a, k, isKey)
	case pageAccount:
		pressed, cmd := s.account.update(msg)
		if pressed == "go" && s.account.valid() {
			if s.fresh {
				s.page = pageStorage
				return cmd
			}
			s.busy = "Looking at the backups in storage..."
			return a.ask(s, func() tea.Msg {
				ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
				defer cancel()
				n, err := a.be.servers(ctx, s.base)
				return namesMsg{n, err}
			})
		}
		return cmd
	case pageStorage:
		pressed, cmd := s.storage.update(msg)
		if pressed == "go" && s.storage.valid() {
			c := &config.Config{Storage: storageOf(s.storage)}
			if err := c.Check(); err != nil {
				a.fail(err)
				return nil
			}
			s.busy = "Writing, reading and deleting a small test object..."
			return a.ask(s, func() tea.Msg {
				ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
				defer cancel()
				n, err := a.be.tryStorage(ctx, c)
				return namesMsg{n, err}
			})
		}
		return cmd
	case pageKeys:
		pressed, cmd := s.recipients.update(msg)
		if pressed == "go" && s.recipients.valid() {
			if s.recipients.value("how") == "own" {
				if s.recipients.value("k1") == s.recipients.value("k2") {
					a.fail(errors.New("the recovery key must be another one"))
					return nil
				}
				s.review()
				return nil
			}
			return s.makeKeys(a)
		}
		return cmd
	case pageNewKey:
		return s.updateNewKey(a, msg)
	case pageReview:
		if isKey && k.String() == "enter" {
			return s.apply(a)
		}
	case pageApply:
		switch {
		case !isKey:
		case s.done && k.String() == "enter":
			a.home()
			return a.push(&backupScreen{server: s.plan.entry().Name, at: 1})
		case !s.done && k.String() == "enter":
			return s.apply(a)
		}
	}
	return nil
}

func (s *setupScreen) updateServer(a *app, k tea.KeyPressMsg, isKey bool) tea.Cmd {
	if !isKey {
		return nil
	}
	switch k.String() {
	case "up", "k":
		s.at = max(0, s.at-1)
	case "down", "j":
		s.at = min(max(len(s.found)-1, 0), s.at+1)
	case "R":
		return s.init(a)
	case "enter":
		if len(s.found) == 0 {
			return nil
		}
		srv := s.found[s.at]
		s.busy = "Asking the server about itself..."
		return a.ask(s, func() tea.Msg {
			i, err := a.be.look(a.ctx, &srv)
			return infoMsg{srv, i, err}
		})
	}
	return nil
}

// makeKeys creates two key pairs. They exist only in memory.
func (s *setupScreen) makeKeys(a *app) tea.Cmd {
	s.made, s.key = nil, 0
	for range 2 {
		id, err := age.GenerateX25519Identity()
		if err != nil {
			a.fail(err)
			return nil
		}
		s.made = append(s.made, id)
	}
	s.page = pageNewKey
	s.askBack()
	return nil
}

func (s *setupScreen) askBack() {
	f := secretField("back", "Paste it here", "Copy the key from the place where you saved it, not from this screen. This shows that the saved copy is complete.")
	want := s.made[s.key].String()
	f.check = func(v string) error {
		if !strings.EqualFold(v, want) {
			return errors.New("this is not the key above. Check your saved copy")
		}
		return nil
	}
	s.back = newForm(f, buttonField("go", "I saved it"))
}

func (s *setupScreen) updateNewKey(a *app, msg tea.Msg) tea.Cmd {
	pressed, cmd := s.back.update(msg)
	if pressed == "go" && s.back.valid() {
		if s.key++; s.key < len(s.made) {
			s.askBack()
			return nil
		}
		s.recipients.get("k1").text.SetValue(s.made[0].Recipient().String())
		s.recipients.get("k2").text.SetValue(s.made[1].Recipient().String())
		s.recipients.get("how").pick("own") // the page now shows the public keys
		s.made, s.back = nil, nil
		s.review()
	}
	return cmd
}

// review builds the plan and shows it.
func (s *setupScreen) review() {
	srv, f := s.found[s.at], s.account
	p := &setupPlan{server: srv, info: s.info, fresh: s.fresh, role: f.value("role"), password: f.value("pass"), files: map[string]string{}}
	if s.plan != nil {
		p.files = s.plan.files
	}
	if s.info != nil {
		if old := s.plan; old != nil && old.created && old.server == srv { // an earlier try got this far
			p.role, p.password, p.created = old.role, old.password, true
		} else {
			p.role, p.password = s.info.NewRole(), pgsetup.NewPassword()
		}
	}
	c := &config.Config{}
	if s.fresh {
		c.SpoolDir, c.Storage = spoolDir, storageOf(s.storage)
		c.Encryption.PublicKeys = []string{s.recipients.value("k1")}
		if k := s.recipients.value("k2"); k != "" {
			c.Encryption.PublicKeys = append(c.Encryption.PublicKeys, k)
		}
	} else {
		*c = *s.base
		c.Servers = slices.Clone(s.base.Servers)
	}
	e := config.Server{Name: f.value("name"), DockerContainer: srv.Container, BinDir: srv.BinDir, User: p.role, Every: f.value("every"), Night: f.value("night"), Dump: f.value("dump")}
	if srv.Port != 5432 {
		e.Port = srv.Port
	}
	c.Servers = append(c.Servers, e)
	p.cfg = c
	s.plan, s.page, s.results, s.done = p, pageReview, nil, false
}

func (s *setupScreen) apply(a *app) tea.Cmd {
	s.page, s.results, s.busy = pageApply, nil, "Working..."
	s.news = make(chan check.Result, 16)
	news, plan := s.news, s.plan
	work := a.ask(s, func() tea.Msg {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Minute)
		defer cancel()
		err := a.be.apply(ctx, plan, func(r check.Result) { news <- r })
		close(news)
		return appliedMsg{err}
	})
	return tea.Batch(work, s.listen(a))
}

func (s *setupScreen) listen(a *app) tea.Cmd {
	news := s.news
	return func() tea.Msg {
		r, ok := <-news
		if !ok {
			return nil
		}
		return answer{s, resultMsg(r)}
	}
}

func (s *setupScreen) keys(*app) []hint {
	switch s.page {
	case pageServer:
		return []hint{{"↑↓", "choose"}, {"enter", "this one"}, {"R", "look again"}, {"esc", "back"}}
	case pageReview:
		return []hint{{"enter", "do it"}, {"esc", "change something"}}
	case pageApply:
		if s.done {
			return []hint{{"enter", "take the first full backup"}, {"esc", "later"}}
		}
		if s.busy == "" {
			return []hint{{"enter", "try again"}, {"esc", "back"}}
		}
		return nil
	}
	return []hint{{"↑↓", "move"}, {"←→", "change"}, {"enter", "next"}, {"esc", "back"}}
}

func (s *setupScreen) view(a *app, w, h int) string {
	if s.busy != "" && s.page != pageApply {
		return "\n" + s.busy
	}
	para := func(t string) string { return wrap(t, w-2) }
	switch s.page {
	case pageServer:
		if len(s.found) == 0 {
			return "\n" + para("No running PostgreSQL server was found, neither in Docker nor in "+strings.Join(pgsetup.SocketDirs, " or ")+".\n\nStart it and press R. If it runs in an unusual way, write "+clean(a.over.path)+" by hand; the file explains every setting. Run pgstash with sudo if you haven't.")
		}
		out := []string{"", bold.Render("Which server do you want to back up?"), ""}
		for i, f := range s.found {
			if i == s.at {
				out = append(out, accent.Render("› ")+bold.Render(clean(f.Label())))
			} else {
				out = append(out, "  "+clean(f.Label()))
			}
		}
		return strings.Join(append(out, "", faint.Render("Nothing is changed before the last page.")), "\n")
	case pageAccount:
		var out []string
		if i := s.info; i != nil {
			out = append(out, faint.Render(fmt.Sprintf("PostgreSQL %s, %s of data", clean(i.Version), fsutil.Size(i.Bytes))))
			if !i.Checksums {
				out = append(out, warn.Render("! "+para("Page checksums are off. Damage in the live data can get into backups unnoticed.")))
			}
			if n := spoolNote(a.be, spoolDir, i.Bytes); n != "" {
				out = append(out, warn.Render(para("! "+n)))
			}
		} else {
			out = append(out, warn.Render(para("! pgstash can't get in as the superuser: "+clean(s.infoErr.Error()))), "Run these statements yourself, with a password of your own:")
			for _, l := range pgsetup.Explain(pgsetup.Role, false, true) {
				out = append(out, "  "+l)
			}
		}
		head := strings.Join(append(out, ""), "\n")
		return "\n" + head + "\n" + s.account.view(w, h-strings.Count(head, "\n")-2)
	case pageStorage:
		return "\n" + bold.Render("Where should the backups go?") + "\n\n" + s.storage.view(w, h-3)
	case pageKeys:
		return "\n" + bold.Render("Who can open the backups?") + "\n\n" + s.recipients.view(w, h-3)
	case pageNewKey:
		name := []string{"Private key 1 of 2", "Private key 2 of 2: the recovery key"}[s.key]
		text := []string{"Save this whole line, for example in a password manager. It is shown only now and is not stored on this server. Without a private key, nobody can open your backups, not even you.",
			"Save it in another place than the first one. Either of the two is enough to open the backups."}[s.key]
		return "\n" + bold.Render(name) + "\n\n" + para(text) + "\n\n" + s.made[s.key].String() + "\n\n" + s.back.view(w, h-11)
	case pageReview:
		return s.viewReview(a, w)
	case pageApply:
		return s.viewApply(w, h)
	}
	return ""
}

func (s *setupScreen) viewReview(a *app, w int) string {
	timer := "a timer starts pgstash every 15 minutes"
	if a.over.timer == timerUnknown {
		timer = "there is no systemd here: let cron run \"pgstash run\" every 15 minutes"
	}
	p := s.plan
	e := p.entry()
	out := []string{"", bold.Render("This is what will happen:"), ""}
	if s.info != nil {
		out = append(out, "In PostgreSQL ("+clean(p.server.Label())+"):")
		for _, l := range pgsetup.Explain(p.role, s.info.Summaries, p.dumps()) {
			out = append(out, "  "+l)
		}
		out = append(out, "")
	}
	out = append(out, "On this machine:", "  the settings go to /etc/pgstash and temporary files to "+clean(p.cfg.SpoolDir), "  "+timer, "")
	dump := ""
	if p.dumps() {
		dump = ", pg_dump " + e.Dump
	}
	out = append(out, wrap(fmt.Sprintf("Backups of %s to the bucket %s: changes every %s, a daily one at %s, a full one once a week%s", e.Name, clean(p.cfg.Storage.Bucket), e.Every, e.Night, dump), w-2))
	if slices.Contains(s.taken, e.Name) {
		out = append(out, "", warn.Render(wrap("! Storage already has backups named "+e.Name+". Go on only if they are from this same server. Otherwise go back and use another name.", w-2)))
	}
	return strings.Join(out, "\n")
}

func resultLine(r check.Result, w int) string {
	switch {
	case r.Err != nil:
		return wrong.Render("▲ "+clean(r.What)) + "\n" + indent(wrap(strings.Join(cleanLines(r.Err.Error()), "\n"), w-6))
	case r.Note != "":
		return good.Render("● ") + clean(r.What) + "\n" + faint.Render(indent(wrap(clean(r.Note), w-6)))
	}
	return good.Render("● ") + clean(r.What)
}

func indent(s string) string { return "    " + strings.ReplaceAll(s, "\n", "\n    ") }

func (s *setupScreen) viewApply(w, h int) string {
	if s.done { // what was done is no longer interesting, and there is little room
		return "\n" + good.Render("● ") + bold.Render("Everything is set up.") + "\n\n" + lockTable(s.plan.cfg, s.plan.entry(), w) +
			"\n\nNow take the first full backup. Until then, nothing is protected."
	}
	out := []string{""}
	for _, r := range s.results {
		out = append(out, resultLine(r, w))
	}
	switch {
	case s.busy != "":
		out = append(out, "", s.busy)
	case s.err != nil && (len(s.results) == 0 || s.results[len(s.results)-1].Err == nil):
		out = append(out, resultLine(check.Result{What: "setup", Err: s.err}, w))
	case len(s.results) > 0 && strings.HasPrefix(s.results[len(s.results)-1].What, "connect"):
		out = append(out, "", "If PostgreSQL refused the connection, add these lines at the top of", "pg_hba.conf, reload it, and try again:", "")
		for _, l := range pgsetup.HBALines(s.plan.role, s.plan.dumps()) {
			out = append(out, "  "+l)
		}
	}
	lines := strings.Split(strings.Join(out, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-h):], "\n") // the end matters most
}

// lockTable shows the rules that the bucket needs.
func lockTable(c *config.Config, s *config.Server, w int) string {
	var out []string
	how := "If your storage can lock objects, protect these prefixes. Then even someone with this server's access key can't delete backups early:"
	if strings.Contains(c.Storage.Endpoint, ".r2.cloudflarestorage.com") {
		how = "Protect the backups from deletion: add these bucket lock rules in the Cloudflare dashboard (bucket, Settings, Bucket lock rules). Then even someone with this server's access key can't delete them early:"
	}
	out = append(out, wrap(how, w-2), "")
	for _, class := range append(slices.Clone(repo.Classes), repo.ClassDump) {
		if class == repo.ClassDump && s.Dump == schedule.DumpOff {
			continue
		}
		out = append(out, "  "+pad("prefix "+clean(c.Storage.Prefix)+class+"/", 30)+plural(s.LockDays(class), "day"))
	}
	return strings.Join(out, "\n")
}
