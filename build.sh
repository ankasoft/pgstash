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
cd dist
if command -v sha256sum >/dev/null; then sha256sum -- *; else shasum -a 256 -- *; fi >../SHA256SUMS.tmp
mv ../SHA256SUMS.tmp SHA256SUMS
cat SHA256SUMS
