package ui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

// option is one value of a choice.
type option struct{ value, label string }

// field is one line of a form: a text, a choice or a button.
type field struct {
	id, label, help string
	text            *textinput.Model
	options         []option
	at              int
	check           func(string) error // of a text, when it is left
	hidden          func() bool
	err             string
	button          bool
}

func textField(id, label, value, help string) *field {
	t := textinput.New()
	t.Prompt = ""
	t.SetValue(value)
	st := t.Styles()
	st.Cursor.Blink = false
	t.SetStyles(st)
	return &field{id: id, label: label, help: help, text: &t}
}

func secretField(id, label, help string) *field {
	f := textField(id, label, "", help)
	f.text.EchoMode = textinput.EchoPassword
	return f
}

func choiceField(id, label, value, help string, options ...option) *field {
	f := &field{id: id, label: label, help: help, options: options}
	f.pick(value)
	return f
}

func buttonField(id, label string) *field { return &field{id: id, label: label, button: true} }

// pick selects a value. One that is not among the options is added, because the
// configuration file allows more than the interface offers.
func (f *field) pick(value string) {
	for i, o := range f.options {
		if o.value == value {
			f.at = i
			return
		}
	}
	if value != "" {
		f.options = append(f.options, option{value, value})
		f.at = len(f.options) - 1
	}
}

func (f *field) value() string {
	switch {
	case f.text != nil:
		return strings.TrimSpace(f.text.Value())
	case len(f.options) > 0:
		return f.options[f.at].value
	}
	return ""
}

// form is a list of fields with a cursor.
type form struct {
	fields []*field
	at     int
}

func newForm(fields ...*field) *form {
	f := &form{fields: fields}
	f.focus()
	return f
}

func (f *form) get(id string) *field {
	for _, x := range f.fields {
		if x.id == id {
			return x
		}
	}
	return &field{}
}

func (f *form) value(id string) string { return f.get(id).value() }

func (f *form) visible(i int) bool { return f.fields[i].hidden == nil || !f.fields[i].hidden() }

func (f *form) focus() {
	for i, x := range f.fields {
		if x.text == nil {
			continue
		}
		if i == f.at {
			x.text.Focus()
		} else {
			x.text.Blur()
		}
	}
}

func (f *form) move(by int) {
	f.fields[f.at].validate()
	for i := f.at + by; i >= 0 && i < len(f.fields); i += by {
		if f.visible(i) {
			f.at = i
			break
		}
	}
	f.focus()
}

func (x *field) validate() bool {
	x.err = ""
	if x.check != nil && x.text != nil {
		if err := x.check(x.value()); err != nil {
			x.err = err.Error()
		}
	}
	return x.err == ""
}

// valid checks everything and goes to the first mistake.
func (f *form) valid() bool {
	for i, x := range f.fields {
		if f.visible(i) && !x.validate() {
			f.at = i
			f.focus()
			return false
		}
	}
	return true
}

// update handles a key or pasted text. pressed is the ID of a button.
func (f *form) update(msg tea.Msg) (pressed string, cmd tea.Cmd) {
	cur := f.fields[f.at]
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "up", "shift+tab":
			f.move(-1)
			return "", nil
		case "down", "tab":
			f.move(1)
			return "", nil
		case "enter":
			if cur.button {
				return cur.id, nil
			}
			f.move(1)
			return "", nil
		case "left", "right":
			if n := len(cur.options); n > 0 {
				step := 1
				if k.String() == "left" {
					step = n - 1
				}
				cur.at = (cur.at + step) % n
				return "", nil
			}
		}
	}
	if cur.text != nil {
		t, cmd := cur.text.Update(msg)
		*cur.text = t
		cur.err = ""
		return "", cmd
	}
	return "", nil
}

// editing reports whether keys are text at the moment.
func (f *form) editing() bool { return f.fields[f.at].text != nil }

// view shows as many fields as fit, and the help of the current one below.
func (f *form) view(w, h int) string {
	label := 0
	for i, x := range f.fields {
		if f.visible(i) && !x.button {
			label = max(label, len(x.label)+2)
		}
	}
	var lines []string
	cur := 0
	for i, x := range f.fields {
		if !f.visible(i) {
			continue
		}
		here := i == f.at
		mark := "  "
		if here {
			mark, cur = accent.Render("› "), len(lines)
		}
		if x.button {
			l := "[ " + x.label + " ]"
			if here {
				l = accent.Render(l)
			}
			lines = append(lines, "", mark+l)
			if here {
				cur = len(lines) - 1
			}
			continue
		}
		l := pad(x.label, label)
		if here {
			l = bold.Render(l)
		}
		switch {
		case x.text != nil:
			x.text.SetWidth(max(w-label-6, 10))
			v := x.text.View()
			if !here && x.value() == "" {
				v = faint.Render("–")
			}
			l += "  " + v // in line with the choices
		case here:
			l += accent.Render("‹ ") + clean(x.options[x.at].label) + accent.Render(" ›")
		default:
			l += "  " + clean(x.options[x.at].label)
		}
		lines = append(lines, mark+l)
		if x.err != "" {
			for _, e := range strings.Split(wrap(clean(x.err), w-label-6), "\n") {
				lines = append(lines, strings.Repeat(" ", label+4)+wrong.Render("! "+e))
			}
		}
	}
	var help []string
	if t := f.fields[f.at].help; t != "" {
		for _, l := range strings.Split(wrap(t, w-2), "\n") {
			help = append(help, faint.Render(l))
		}
	}
	room := max(h-len(help)-1, 3)
	from, to := window(len(lines), cur, room)
	out := lines[from:to]
	if len(help) > 0 {
		out = append(append(append([]string{}, out...), ""), help...)
	}
	return strings.Join(out, "\n")
}

// question asks before something that can't be taken back or has a price.
type question struct {
	name, text string
	yes        string // what y does
	then       func(a *app) tea.Cmd
}

func (q *question) title() string       { return q.name }
func (q *question) init(a *app) tea.Cmd { return nil }
func (q *question) keys(*app) []hint {
	return []hint{{"y", q.yes}, {"n", "no, go back"}}
}

func (q *question) update(a *app, msg tea.Msg) tea.Cmd {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "y", "Y":
			a.pop()
			return q.then(a)
		case "n", "N", "esc", "q":
			a.pop()
		}
	}
	return nil
}

func (q *question) view(_ *app, w, _ int) string { return "\n" + wrap(q.text, w-2) }
