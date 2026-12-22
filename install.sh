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

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"; rm -f "$bin/.pgstash.new"' EXIT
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
	if [ -z "${PGSTASH_URL:-}" ] && command -v gh >/dev/null && gh auth status >/dev/null 2>&1; then
		gh attestation verify "$tmp/$file" --repo "$repo" >/dev/null || fail "GitHub does not confirm that $file was built from the source code of $repo"
		echo "GitHub confirms that it was built from the source code of $repo"
	else
		echo "Its checksum is right. To check its origin as well, install and log in to GitHub's"
		echo "gh program first, or run: gh attestation verify $bin/pgstash --repo $repo"
	fi

	old=$("$bin/pgstash" version 2>/dev/null || true)
	mkdir -p "$bin"
	cp "$tmp/$file" "$bin/.pgstash.new"
	chmod 755 "$bin/.pgstash.new"
	new=$("$bin/.pgstash.new" version) || fail "the downloaded program does not run on this machine"
	# Renaming is safe even while a backup is running.
	mv "$bin/.pgstash.new" "$bin/pgstash"

	if [ -n "$old" ]; then
		echo "Upgraded from $old to $new"
	else
		echo "Installed $new in $bin"
	fi

	[ -d "$etc" ] || mkdir -m 700 "$etc"
	if [ -e "$etc/config.toml" ]; then
		echo "Kept the configuration in $etc/config.toml"
		return
	fi
	(umask 077 && cp "$tmp/config.example.toml" "$etc/config.toml")
	cat <<-END

		Next steps:
		  1. On ANOTHER computer, create your keys:  pgstash keygen key.txt
		  2. Edit $etc/config.toml
		  3. Test it:                                pgstash check
		  4. Take the first backup:                  pgstash backup <server>
		  5. Switch on scheduled backups:            pgstash schedule on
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
