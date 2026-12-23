package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/ankasoft/pgstash/internal/config"
	"github.com/ankasoft/pgstash/internal/fsutil"
	"github.com/ankasoft/pgstash/internal/pg"
	"github.com/ankasoft/pgstash/internal/repo"
	"github.com/ankasoft/pgstash/internal/restore"
)

// restoreScreen asks for what a restore needs, and starts it.
type restoreScreen struct {
	cfg   *config.Config
	m     *repo.Manifest
	chain []*repo.Manifest
	err   error

	programs []program
	looked   bool
	form     *form
	busy     bool
}

const reserve = 5 << 30 // the same as the default of the command

func newRestore(a *app, c *config.Config, l *listing, m *repo.Manifest) *restoreScreen {
	s := &restoreScreen{cfg: c, m: m}
	s.chain, s.err = repo.Chain(l.usable, m)
	return s
}

func (s *restoreScreen) title() string { return s.m.Server + " › Restore" }

func (s *restoreScreen) dump() bool { return s.m.Class == repo.ClassDump }

func (s *restoreScreen) init(a *app) tea.Cmd {
	if s.err != nil {
		return nil
	}
	return a.ask(s, func() tea.Msg { return a.be.programs(a.ctx, s.m) })
}

func (s *restoreScreen) keys(*app) []hint {
	return []hint{{"↑↓", "move"}, {"←→", "change"}, {"enter", "next"}, {"esc", "back"}}
}

const otherImage = "other"

func (s *restoreScreen) build(a *app) {
	var how []option
	for i, p := range s.programs {
		how = append(how, option{fmt.Sprint(i), p.label})
	}
	how = append(how, option{otherImage, "another Docker image"})
	image := textField("image", "Image", fmt.Sprintf("postgres:%d", s.m.Postgres.Major()), "An image with PostgreSQL "+fmt.Sprint(s.m.Postgres.Major())+" and the extensions your database loads at startup.")
	image.check = func(v string) error {
		if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t") {
			return errors.New("this is not the name of an image")
		}
		return nil
	}
	key := textField("key", "Private key", "", "The path of the key file, or the key itself (AGE-SECRET-KEY-...). A pasted key is kept only while the restore runs. Without the private key, nobody can open the backup.")
	key.check = func(v string) error {
		if v == "" {
			return errors.New("the private key is needed")
		}
		if !isKey(v) && !filepath.IsAbs(v) {
			return errors.New("use the full path, such as /root/key.txt")
		}
		return a.be.keyFits(v, s.chain)
	}
	free := fmt.Sprintf("/var/lib/pgstash-restored/%s-%s", s.m.Server, pointOf(s.m).Local().Format("20060102-1504"))
	for n, base := 2, free; n < 100; n++ {
		if _, err := os.Lstat(free); err != nil {
			break
		}
		free = fmt.Sprintf("%s-%d", base, n)
	}
	dir := textField("dir", "New directory", free,
		"The restored data goes here. The directory must not exist yet. No live server is touched.")
	dir.check = func(v string) error { return s.checkDir(a, v) }
	try := choiceField("try", "Test", "yes", "The test starts the restored server without network and reads every table. Skip it only if the server can't start without extensions that you will install later. The files are verified in any case.",
		option{"yes", "start it and read all tables (recommended)"}, option{"no", "only verify the files"})
	try.hidden = s.dump
	s.form = newForm(key, dir, choiceField("how", "PostgreSQL", "0", "These programs unpack and check the backup. The first choice fits where it was taken. On another system, text may sort differently, and indexes on text would have to be rebuilt.", how...), image, try, buttonField("go", "Continue"))
	image.hidden = func() bool { return s.form == nil || s.form.value("how") != otherImage }
	s.form.focus()
}

// parentOf returns the closest directory that exists.
func parentOf(dir string) string {
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() || p == filepath.Dir(p) {
			return p
		}
	}
}

func (s *restoreScreen) checkDir(a *app, v string) error {
	if !filepath.IsAbs(v) || filepath.Clean(v) == "/" {
		return errors.New("use a full path, such as /var/lib/restored")
	}
	if strings.ContainsAny(v, ",\"\n") {
		return errors.New("the path must not contain commas or quotes")
	}
	if es, err := os.ReadDir(v); err == nil && len(es) > 0 {
		return errors.New("this directory has files in it. Use a new one")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !s.dump() && s.plan().program.image != "" {
		if err := pg.CheckTarget(v); err != nil {
			return err
		}
	}
	need, err := restore.Need(s.chain)
	if err != nil {
		return err
	}
	free, err := a.be.free(parentOf(v))
	if err != nil {
		return err
	}
	if free-need < reserve {
		return fmt.Errorf("the restore needs about %s and leaves at least %s free, but this disk has only %s", fsutil.Size(need), fsutil.Size(reserve), fsutil.Size(free))
	}
	return nil
}

func (s *restoreScreen) plan() restorePlan {
	p := restorePlan{m: s.m, key: s.form.value("key"), dir: filepath.Clean(s.form.value("dir")), noStart: s.form.value("try") == "no"}
	if h := s.form.value("how"); h == otherImage {
		p.program = program{image: s.form.value("image"), label: "Docker image " + s.form.value("image")}
	} else {
		var i int
		fmt.Sscan(h, &i)
		p.program = s.programs[i]
	}
	return p
}

func (s *restoreScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case []program:
		s.programs, s.looked = msg, true
		if len(msg) == 0 {
			s.err = fmt.Errorf("neither Docker nor the programs of PostgreSQL %d were found here. Install one of them, then try again", s.m.Postgres.Major())
			return nil
		}
		s.build(a)
		return nil
	case startedMsg:
		s.busy = false
		if msg.err != nil {
			a.fail(msg.err)
			return nil
		}
		a.home()
		return a.push(&jobScreen{id: msg.id})
	case tea.KeyPressMsg:
		if msg.String() == "esc" {
			a.pop()
			return nil
		}
	}
	if s.form == nil || s.busy {
		return nil
	}
	pressed, cmd := s.form.update(msg)
	k := s.form.get("key")
	if v := k.text.Value(); keyRE.MatchString(v) && !isKey(v) { // a whole key file
		k.text.SetValue(strings.ReplaceAll(onlyKeys(v), "\n", " "))
	}
	if isKey(k.text.Value()) {
		k.text.EchoMode = textinput.EchoPassword // nobody should read it from the screen
	} else {
		k.text.EchoMode = textinput.EchoNormal
	}
	if pressed == "go" && s.form.valid() {
		return a.push(&question{name: s.title(), text: s.summary(a), yes: "yes, start the restore", then: s.start})
	}
	return cmd
}

func (s *restoreScreen) summary(a *app) string {
	p := s.plan()
	key := "from " + clean(p.key)
	if isKey(p.key) {
		key = "as pasted"
	}
	then := "start the copy without network, read all tables, and stop it again"
	if p.noStart {
		then = "verify the files. The copy is not started"
	}
	if s.dump() {
		then = "read every dump file to the end. No server is changed; you get the commands that load the dump"
	}
	t := fmt.Sprintf("Server:       %s, PostgreSQL %s\nPoint:        %s\nBackup:       %s (%s)\nInto:         %s\nPrivate key:  %s\nPrograms:     %s\n%s\n\nThen: %s.",
		clean(s.m.Server), clean(s.m.Postgres.Version), pointOf(s.m).Local().Format(full), s.m.ID, plural(len(s.chain), "part"), clean(p.dir), key, clean(p.program.label), summary(s.chain), then)
	if len(s.cfg.Servers) > 0 {
		t += "\n\nThis machine also runs a live server. The restore gives way to it, but it still uses the disk and the network. Another machine is better if you have one."
	}
	return t
}

type startedMsg struct {
	id  string
	err error
}

func (s *restoreScreen) start(a *app) tea.Cmd {
	s.busy = true
	p := s.plan()
	return a.ask(s, func() tea.Msg {
		// The command wants an existing parent, so that a typing error doesn't
		// fill the wrong disk. Here the user has just confirmed the path.
		if err := os.MkdirAll(filepath.Dir(p.dir), 0o755); err != nil {
			return startedMsg{err: err}
		}
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		id, err := a.be.startRestore(ctx, s.cfg, p)
		return startedMsg{id, err}
	})
}

func (s *restoreScreen) view(a *app, w, h int) string {
	switch {
	case s.err != nil:
		return "\nThis backup can't be restored:\n\n" + wrong.Render(wrap(clean(s.err.Error()), w-2))
	case s.form == nil:
		return "\nLooking for PostgreSQL programs..."
	case s.busy:
		return "\nStarting..."
	}
	head := bold.Render("To "+pointOf(s.m).Local().Format(full)) + faint.Render("  "+classNames[s.m.Class]+", PostgreSQL "+clean(s.m.Postgres.Version))
	return "\n" + head + "\n" + faint.Render(summary(s.chain)) + "\n\n" + s.form.view(w, h-4)
}

// openStorage asks for the storage of another machine, whose configuration may be
// lost.
type openStorage struct {
	form  *form
	busy  bool
	names []string
	at    int
	cfg   *config.Config
}

// storageFields are used here and in the setup.
func storageFields() []*field {
	service := choiceField("service", "Service", "r2", "", option{"r2", "Cloudflare R2"}, option{"aws", "AWS S3"}, option{"other", "other S3 compatible"})
	is := func(names ...string) func() bool {
		return func() bool {
			for _, n := range names {
				if service.value() == n {
					return false
				}
			}
			return true
		}
	}
	need := func(what string) func(string) error {
		return func(v string) error {
			if v == "" {
				return errors.New(what + " is needed")
			}
			if strings.ContainsFunc(v, func(r rune) bool { return r <= ' ' || r == '"' || r == '\\' }) {
				return errors.New("there must be no spaces or quotes in it")
			}
			return nil
		}
	}
	account := textField("account", "Account ID", "", "32 characters, on the R2 overview page of the Cloudflare dashboard. For a bucket with a jurisdiction, choose \"other\" and type in its endpoint.")
	account.check = func(v string) error {
		if len(v) != 32 || strings.Trim(strings.ToLower(v), "0123456789abcdef") != "" {
			return errors.New("an account ID has 32 characters, 0-9 and a-f")
		}
		return nil
	}
	account.hidden = is("r2")
	endpoint := textField("endpoint", "Endpoint", "", "For example https://storage.example.com")
	endpoint.check = func(v string) error {
		if !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://") {
			return errors.New("the endpoint must start with https://")
		}
		return need("the endpoint")(v)
	}
	endpoint.hidden = is("other")
	region := textField("region", "Region", "", "For example eu-central-1")
	region.check, region.hidden = need("the region"), is("aws")
	style := choiceField("path_style", "Address", "no", "Many self-hosted services need the bucket in the path.", option{"no", "bucket.host"}, option{"yes", "host/bucket"})
	style.hidden = is("other")
	bucket := textField("bucket", "Bucket", "", "")
	bucket.check = need("the bucket")
	id := textField("id", "Access key ID", "", "On R2: Manage API tokens, with \"Object Read & Write\" for this bucket only.")
	id.check = need("the access key ID")
	secret := secretField("secret", "Secret key", "The secret access key. It is not shown.")
	secret.check = need("the secret key")
	prefix := textField("prefix", "Folder", "", "Optional: a folder inside the bucket. Leave it empty if you never set a prefix.")
	return []*field{service, account, endpoint, region, style, bucket, id, secret, prefix}
}

// storageOf turns the fields into a configuration.
func storageOf(f *form) config.Storage {
	st := config.Storage{Bucket: f.value("bucket"), AccessKeyID: f.value("id"), SecretAccessKey: f.value("secret"), Prefix: f.value("prefix"), MaxAttempts: quick}
	switch f.value("service") {
	case "r2":
		st.Endpoint = "https://" + strings.ToLower(f.value("account")) + ".r2.cloudflarestorage.com"
	case "aws":
		st.Region = f.value("region")
	default:
		st.Endpoint, st.PathStyle = strings.TrimRight(f.value("endpoint"), "/"), f.value("path_style") == "yes"
	}
	return st
}

func newOpenStorage(a *app) screen {
	s := &openStorage{}
	if a.over.cfg != nil { // a configuration with storage, but without servers
		s.cfg = a.over.cfg
		return s
	}
	s.form = newForm(append(storageFields(), buttonField("go", "Look for backups"))...)
	return s
}

func (s *openStorage) title() string { return "Restore from storage" }

func (s *openStorage) init(a *app) tea.Cmd {
	if s.cfg != nil {
		return s.look(a)
	}
	return nil
}

func (s *openStorage) keys(*app) []hint {
	if s.names != nil {
		return []hint{{"↑↓", "choose"}, {"enter", "show its backups"}, {"esc", "back"}}
	}
	return []hint{{"↑↓", "move"}, {"←→", "change"}, {"enter", "next"}, {"esc", "back"}}
}

type namesMsg struct {
	names []string
	err   error
}

func (s *openStorage) look(a *app) tea.Cmd {
	s.busy = true
	return a.ask(s, func() tea.Msg {
		ctx, cancel := context.WithTimeout(a.ctx, time.Minute)
		defer cancel()
		n, err := a.be.servers(ctx, s.cfg)
		return namesMsg{n, err}
	})
}

func (s *openStorage) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case namesMsg:
		s.busy = false
		switch {
		case msg.err != nil:
			a.fail(msg.err)
		case len(msg.names) == 0:
			a.fail(errors.New("there are no pgstash backups in this place. Check the bucket and the folder"))
		default:
			s.names = msg.names
			return nil
		}
		if s.form == nil {
			a.pop()
		}
		return nil
	case tea.KeyPressMsg:
		if msg.String() == "esc" {
			if s.names != nil && s.form != nil {
				s.names = nil
			} else {
				a.pop()
			}
			return nil
		}
		if s.names != nil {
			switch msg.String() {
			case "up", "k":
				s.at = max(0, s.at-1)
			case "down", "j":
				s.at = min(len(s.names)-1, s.at+1)
			case "enter":
				return a.push(&listScreen{server: s.names[s.at], cfg: s.cfg, restore: true})
			}
			return nil
		}
	}
	if s.busy || s.form == nil {
		return nil
	}
	pressed, cmd := s.form.update(msg)
	if pressed == "go" && s.form.valid() {
		s.cfg = &config.Config{Storage: storageOf(s.form)}
		if err := s.cfg.Check(); err != nil {
			a.fail(err)
			return nil
		}
		return s.look(a)
	}
	return cmd
}

func (s *openStorage) view(a *app, w, h int) string {
	switch {
	case s.busy:
		return "\nReading storage..."
	case s.names != nil:
		out := []string{"", "Whose backup do you want to restore?", ""}
		from, to := window(len(s.names), s.at, h-4)
		for i, n := range s.names[from:to] {
			if from+i == s.at {
				out = append(out, accent.Render("› ")+bold.Render(clean(n)))
			} else {
				out = append(out, "  "+clean(n))
			}
		}
		return strings.Join(out, "\n")
	}
	return "\n" + s.form.view(w, h-1)
}
