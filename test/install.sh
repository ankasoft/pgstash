#!/bin/sh
# Installs pgstash from GitHub with the command in the README, on a machine that
# nobody needs, such as a container. VERSION must be the newest release:
#
#   docker run --rm -v "$PWD/test:/test:ro" debian:13 /test/install.sh VERSION [OLD]
#
# With OLD, it installs that version first and then upgrades it.
set -eu

version=$1 old=${2:-}
conf=/etc/pgstash/config.toml

fail() {
	echo "FAILED: $*" >&2
	exit 1
}

install() {
	curl -fsSL https://raw.githubusercontent.com/ankasoft/pgstash/main/install.sh >/tmp/install.sh
	PGSTASH_VERSION=${1:-} sh /tmp/install.sh
}

is() {
	[ "$(pgstash version)" = "pgstash $1" ] || fail "this is $(pgstash version), not pgstash $1"
}

[ ! -e "$conf" ] || fail "pgstash is already configured here"
if command -v apk >/dev/null; then
	apk add -q curl
else
	apt-get update -qq && apt-get install -qq -y curl ca-certificates >/dev/null
fi

if [ -n "$old" ]; then
	install "$old"
	is "$old"
	echo "# mine" >>"$conf"
fi
install
is "$version"
[ "$(stat -c %a "$conf")" = 600 ] || fail "others can read $conf"
[ -z "$old" ] || [ "$(tail -n 1 "$conf")" = "# mine" ] || fail "the upgrade changed $conf"
echo "OK: $(pgstash version) on $(uname -m)"
