# Repository format, version 1

This document describes how pgstash stores backups. It is the contract between
versions of the tool: a newer pgstash must be able to restore every format that
an older one wrote.

The format is not frozen until the first release.

## Layout

```
<prefix><class>/<server>/<backup-id>/
    base.tar.zst.age.00001
    base.tar.zst.age.00002
    pg_wal.tar.zst.age.00001
    backup_manifest.zst.age.00001
    manifest.json
```

- `<class>` is `full`, `daily`, `hourly4`, `frequent` or `dump`. It comes first
  because Cloudflare R2 applies bucket locks by key prefix, and each class is
  kept for a different time.
- `<server>` is the name from the configuration file.
- `<backup-id>` is a UTC timestamp followed by random characters, for example
  `20261222T143000Z-k3v9x2ma`. Every attempt gets a new one. A locked object
  can't be overwritten, so pgstash never writes to the same key twice on purpose.

## Files and objects

A backup consists of **files**. Each file is encrypted as a single stream, and
that stream is cut into numbered **objects** of at most 4 GiB. Joining the
objects in order gives one ordinary `age` file.

| File | Content |
|---|---|
| `base.tar.zst` | Data directory from `pg_basebackup`, tar, zstd |
| `pg_wal.tar.zst` | WAL needed to make the backup consistent, tar, zstd |
| `backup_manifest.zst` | PostgreSQL's own backup manifest, zstd |

## `manifest.json`

The manifest is written last, after every other object is in place. **A backup
without a manifest does not exist**: `list` doesn't show it and `restore` won't
use it.

The manifest is **not encrypted**. The server needs it to choose a parent for the
next backup and to rebuild its catalog, and the server has no private key.
Anyone who can read the bucket can therefore see:

- the configured server name, backup times and sizes
- the PostgreSQL version, system identifier, timeline and WAL positions
- the name of the first superuser
- the container image name, for servers that run in Docker
- the public keys that can open the backup, and SHA-256 hashes of the encrypted
  objects

It never contains data, database or table names, passwords or private keys.

The hashes detect damage and missing objects. They don't prove who wrote a
backup: `age` encrypts to a public key, so anyone with that key and write access
to the bucket can create a backup that decrypts correctly. For this reason
pgstash never starts PostgreSQL with configuration taken from a backup.

## Encryption

Files are encrypted with [age](https://age-encryption.org/v1) to every public key
in the configuration. Any one of the matching private keys opens the backup. Two
are recommended: one for normal use and a recovery key stored somewhere else.

## Restoring without pgstash

You need `age`, `zstd`, `tar` and the PostgreSQL programs of the same major
version. Download the objects of one full backup, then:

```sh
mkdir -m 700 data
cat base.tar.zst.age.*        | age -d -i key.txt | zstd -d | tar -x -C data
cat pg_wal.tar.zst.age.*      | age -d -i key.txt | zstd -d | tar -x -C data/pg_wal
cat backup_manifest.zst.age.* | age -d -i key.txt | zstd -d > data/backup_manifest
pg_verifybackup data
```

Before you start PostgreSQL, read `data/postgresql.conf` and
`data/postgresql.auto.conf`. They come from the original server and may point to
its data directory, archive command or primary.
