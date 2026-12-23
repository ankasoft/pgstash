#!/bin/sh
# Installs or upgrades pgstash:
#
#   curl -fsSL https://raw.githubusercontent.com/ankasoft/pgstash/main/install.sh | sudo sh
#
# It puts one program into /usr/local/bin and an example configuration into
# /etc/pgstash. It never changes an existing configuration, and it doesn't switch
# on scheduled backups by itself.
#
# Set PGSTASH_VERSION, for example to v0.1.0, to get that version instead of the
# newest one.

set -eu

# Everything is in a function that is called on the last line, so that a download
# that was cut off does nothing.
main() {
	repo=ankasoft/pgstash
	bin=/usr/local/bin
	etc=/etc/pgstash

	[ "$(uname -s)" = Linux ] || fail "pgstash runs on Linux only"
	[ "$(id -u)" = 0 ] || fail "please run this as root, for example with: curl ... | sudo sh"
	case "$(uname -m)" in
	x86_64 | amd64) file=pgstash-linux-amd64 ;;
	aarch64 | arm64) file=pgstash-linux-arm64 ;;
	*) fail "there is no pgstash for $(uname -m)" ;;
	esac
	command -v sha256sum >/dev/null || fail "sha256sum is missing"

	if [ -n "${PGSTASH_URL:-}" ]; then # for tests and mirrors
		url=$PGSTASH_URL
	elif [ -n "${PGSTASH_VERSION:-}" ]; then
		url=https://github.com/$repo/releases/download/$PGSTASH_VERSION
	else
		url=https://github.com/$repo/releases/latest/download
	fi

	staged='' conf=''
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"; rm -f ${staged:+"$staged"} ${conf:+"$conf"}' EXIT
	trap 'exit 1' HUP INT TERM

	echo "Downloading $file"
	for f in "$file" config.example.toml SHA256SUMS; do
		download "$url/$f" "$tmp/$f" || fail "could not download $url/$f"
	done
	for f in "$file" config.example.toml; do
		# Exactly one line must name the file, or nothing would be checked.
		grep "^[0-9a-f]\{64\}  $f\$" "$tmp/SHA256SUMS" >"$tmp/sum" || fail "SHA256SUMS does not name $f"
		(cd "$tmp" && sha256sum -c sum >/dev/null 2>&1) || fail "$f is damaged: its checksum is wrong"
	done
	if [ -z "${PGSTASH_URL:-}" ] && command -v gh >/dev/null && gh attestation verify --help >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then
		gh attestation verify "$tmp/$file" --repo "$repo" >/dev/null || fail "GitHub does not confirm that $file was built from the source code of $repo"
		echo "GitHub confirms that it was built from the source code of $repo"
	else
		echo "Its checksum is right. To check its origin as well, install and log in to a recent"
		echo "version of GitHub's gh program first, or run: gh attestation verify $bin/pgstash --repo $repo"
	fi

	old=$("$bin/pgstash" version 2>/dev/null || true)
	mkdir -p "$bin"
	staged=$(mktemp "$bin/.pgstash.XXXXXX") # its own, in case someone else installs now
	cp "$tmp/$file" "$staged"
	chmod 755 "$staged"
	new=$("$staged" version) || fail "the downloaded program does not run on this machine"
	# Renaming is safe even while a backup is running.
	mv "$staged" "$bin/pgstash"

	if [ -n "$old" ]; then
		echo "Upgraded from $old to $new"
	else
		echo "Installed $new in $bin"
	fi

	# shellcheck disable=SC2174 # /etc is there
	mkdir -p -m 700 "$etc"
	if [ -e "$etc/config.toml" ]; then
		echo "Kept the configuration in $etc/config.toml"
		return
	fi
	conf=$(mktemp "$etc/.config.XXXXXX")
	cat "$tmp/config.example.toml" >"$conf" # stays private; with cp, it does not on Alpine
	# Unlike mv, ln never replaces a configuration that appeared in the meantime.
	if ! ln "$conf" "$etc/config.toml" 2>/dev/null; then
		[ -e "$etc/config.toml" ] || fail "could not write $etc/config.toml"
		echo "Kept the configuration in $etc/config.toml"
		return
	fi
	cat <<-END

		Next steps:
		  1. On ANOTHER computer, create your keys:  age-keygen -o key.txt
		     (from https://github.com/FiloSottile/age; on Linux also: pgstash keygen key.txt)
		  2. Here, set everything up, or restore:    sudo pgstash

		Without the terminal UI: edit $etc/config.toml, then run
		pgstash check, pgstash schedule on, and pgstash backup <server>
	END
}

download() {
	if command -v curl >/dev/null; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif command -v wget >/dev/null; then
		wget -q -O "$2" "$1"
	else
		fail "curl or wget is needed"
	fi
}

fail() {
	echo "pgstash was not installed: $*" >&2
	exit 1
}

main
