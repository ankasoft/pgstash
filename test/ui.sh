#!/bin/sh
# Uses the terminal interface like a person would: ui.sh SERVER KEY-FILE
# It needs root, tmux, and scheduled backups of SERVER that work. It changes the
# machine, so it runs only on a CI runner.
set -eu
[ "${CI:-}" = true ]
server=$1 key=$(realpath "$2")
tmux -u new-session -d -s pgstash-ui -x 80 -y 24 pgstash
trap 'tmux kill-session -t pgstash-ui 2>/dev/null || true' EXIT

screen() { tmux capture-pane -p -t pgstash-ui; }
press() { for k; do tmux send-keys -t pgstash-ui "$k" && sleep 0.2; done; }
type_in() { tmux send-keys -t pgstash-ui -l -- "$1" && sleep 0.2; }
see() { # waits until a text is on the screen
	for _ in $(seq 60); do
		screen | grep -qF -- "$1" && return
		sleep 0.5
	done
	echo "\"$1\" doesn't appear:"
	screen
	exit 1
}
passed() { echo "ok: $1"; }

see "$server"
press b
see "What changed since"
press Enter
for _ in $(seq 300); do
	pgstash list "$server" | grep -q frequent && break
	sleep 1
done
pgstash list "$server" | grep frequent
passed "a requested backup"

press r
see "pick a point in time"
see "frequent"
press Enter
see "Private key"
type_in "$(grep AGE-SECRET-KEY "$key")"
press Down Down Down Down
see "› [ Continue ]"
press Enter
see "as pasted"
press y
see "● done"
see "without errors"
ls /var/lib/pgstash-restored/"$server"-*/PG_VERSION
if grep -rl AGE-SECRET-KEY /var/lib/pgstash /var/lib/pgstash-restored; then exit 1; fi
passed "a restore, and the private key is gone"

press Escape s
see "Settings"
press C-a
see "Which server"
press Enter
see "[ Continue ]"
press C-u
type_in second
press Down Down Down Down
see "› [ Continue ]"
press Enter
see "This is what will happen"
press Enter
see "Everything is set up."
pgstash check second
passed "a second server"
press Escape
see "second"
