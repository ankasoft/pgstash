#!/bin/sh
# Builds the files of a release into dist/: build.sh v0.1.0
set -eu
cd "$(dirname "$0")"
version=${1:?usage: build.sh VERSION}
rm -rf dist
mkdir dist
for arch in amd64 arm64; do
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "dist/pgstash-linux-$arch" ./cmd/pgstash
done
cp config.example.toml dist/
# The programs contain other people's code, whose licenses have to come along.
{
	printf 'pgstash contains the following software.\n\n==== Go ====\n\n'
	goroot=$(go env GOROOT)
	cat "$goroot/LICENSE" 2>/dev/null || cat "$goroot/../LICENSE" # Homebrew moves it
	printf '\n==== Tables from Unicode, in Go and other modules ====\n\n'
	cat docs/unicode-license.txt
	packages=$(for arch in amd64 arm64; do
		# shellcheck disable=SC2016 # Go expands it
		GOOS=linux GOARCH=$arch go list -deps -f '{{$p := .}}{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}} {{$p.Dir}}{{end}}{{end}}' ./cmd/pgstash
	done | sort -u)
	files=$(echo "$packages" | while read -r module root dir; do
		found=
		for f in "$root"/LICEN[SC]E* "$root"/COPYING*; do
			[ ! -f "$f" ] || found=1
		done
		[ -n "$found" ] || { echo "no license found for $module" >&2; exit 1; }
		# Some modules contain packages of others, with a license of their own.
		while :; do
			for f in "$dir"/LICEN[SC]E* "$dir"/COPYING* "$dir"/NOTICE*; do
				[ ! -f "$f" ] || echo "$module${f#"$root"} $f"
			done
			[ "$dir" != "$root" ] || break
			dir=$(dirname "$dir")
		done
	done)
	echo "$files" | sort -u | while read -r name f; do
		printf '\n==== %s ====\n\n' "$name"
		cat "$f"
	done
} >dist/THIRD_PARTY_LICENSES.txt
cd dist
if command -v sha256sum >/dev/null; then sha256sum -- *; else shasum -a 256 -- *; fi >../SHA256SUMS.tmp
mv ../SHA256SUMS.tmp SHA256SUMS
cat SHA256SUMS
