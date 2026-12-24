// Package alert tells people when something fails, and when it works again.
package alert

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ankasoft/pgstash/internal/notify"
	"github.com/ankasoft/pgstash/internal/state"
)

// Sender delivers messages.
type Sender interface {
	Channels() []string
	Send(context.Context, notify.Message) error
}

// Desk reports the problems of one server and remembers them in its state.
type Desk struct {
	Server string
	State  *state.State
	Notify Sender
	Log    *slog.Logger
	Now    func() time.Time
}

// CatchUp sends the messages that could not be sent before.
func (d *Desk) CatchUp(ctx context.Context) {
	for kind, text := range d.State.AllUntold() {
		if d.Tell(ctx, "problem", text) {
			d.State.Alerted(kind, d.Now())
		}
	}
}

// Failed reports a problem that happened threshold times in a row, and once a day
// while it lasts.
func (d *Desk) Failed(ctx context.Context, kind, text string, err error, threshold int) {
	if !d.State.Failed(kind, d.Now(), err, threshold) {
		return
	}
	if d.Tell(ctx, "problem", text) {
		d.State.Alerted(kind, d.Now())
	} else if len(d.Notify.Channels()) > 0 {
		d.State.Untold(kind, text)
	}
}

// Worked says that a problem is over, if people know about it.
func (d *Desk) Worked(ctx context.Context, kind string) {
	if p := d.State.Worked(kind); p != nil {
		d.Tell(ctx, "solved", fmt.Sprintf("%s: %s works again. It had failed since %s.", d.Server, kind, p.Since.Local().Format("2006-01-02 15:04")))
	}
}

// Tell sends a message and reports whether someone got it.
func (d *Desk) Tell(ctx context.Context, status, text string) bool {
	if len(d.Notify.Channels()) == 0 {
		return false
	}
	host, _ := os.Hostname()
	if err := d.Notify.Send(ctx, notify.Message{Server: d.Server, Host: host, Status: status, Text: "pgstash on " + host + "\n" + text, Time: d.Now()}); err != nil {
		d.Log.Error("could not send a notification", "server", d.Server, "error", err)
		return false
	}
	return true
}
