# Repository format, version 1

This document describes how pgstash stores backups. It is the contract between
versions of the tool: a newer pgstash must be able to restore every format that
an older one wrote.

The format is not frozen until the first stable release.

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
- `dump` holds logical backups, all others are physical.
- `<server>` is the name from the configuration file.
- `<backup-id>` is a UTC timestamp followed by random characters, for example
  `20261222T143000Z-k3v9x2ma`. Every attempt gets a new one. A locked object
  can't be overwritten, so pgstash never writes to the same key twice on purpose.

Next to the classes there are two more prefixes. Neither may have a bucket lock:

- `check/` holds a test object while `pgstash check` runs.
- `restoring/<server>/<backup-id>/` holds a small object while that backup is being
  restored, on whatever machine. Old backups are not deleted while they are
  restored. It is renewed every 12 hours, and stops counting after 3 days. `pgstash
  drill` does without it if its credentials can only read.

A location without a `manifest.json` is an upload that failed or is still running.
It is deleted when nothing has been added to it for 3 days.

## Files and objects

A backup consists of **files**. Each file is encrypted as a single stream, and
that stream is cut into numbered **objects** of at most 4 GiB. Joining the
objects in order gives one ordinary `age` file.

| File | Content |
|---|---|
| `base.tar.zst` | Data directory from `pg_basebackup` |
| `pg_wal.tar.zst` | WAL needed to make the backup consistent |
| `backup_manifest.zst` | PostgreSQL's own backup manifest |
| `config.tar.zst` | Configuration files that are not in the data directory, with their full paths. Only if there are any |

The extension of an archive names its compression: `.zst`, `.lz4`, `.gz`, or
nothing after `.tar`. Only the data follows the `compression` setting. WAL and
the manifest use zstd, except that `gzip` applies to WAL as well.

`config.tar.zst` holds the main configuration file, `pg_hba.conf`, `pg_ident.conf` and
all files that settings in use come from. It doesn't hold files that `pg_hba.conf` or
`pg_ident.conf` include, nor certificates and keys. Every backup has its own copy, so a
restore needs only the one of the last backup in the chain. In
`manifest.json` it is listed in `extras` instead of `files`: nobody needs it to restore the
data, so a backup without it is still a good one. Versions of pgstash that don't know it
ignore it.

A `dump` consists of other files:

| File | Content |
|---|---|
| `globals.sql.zst` | Roles and tablespaces from `pg_dumpall --globals-only` |
| `db0001.dump`, ... | One database each, from `pg_dump --format=custom`, compressed by `pg_dump` itself |
| `databases.json.zst` | Which file holds which database. It is encrypted because names can be sensitive |

Each database is dumped as of the moment its turn came, so two databases can
differ by the time the first one took.

## Chains

| Class | Contains what changed since |
|---|---|
| `full` | a complete backup |
| `daily` | the newest `full` |
| `hourly4` | the newest `daily` or `full` |
| `frequent` | the newest backup of any class |

`ancestors` in `manifest.json` lists every other backup that is needed to restore
this one, the full backup first and the direct parent last. A chain has at most
32 backups. If one of them is missing, `list` reports the others that need it as
unusable.

### Which backup can be a parent

`pg_basebackup --incremental` needs PostgreSQL's manifest of the parent. The
server can't read it back from storage, so pgstash keeps a copy in the spool
directory. `postgres.manifest_sha256` ties that copy to the published backup.

A server that was put back from an older backup or disk snapshot keeps its system
identifier and its timeline. PostgreSQL then accepts an incremental backup on top
of one from the abandoned history. Every check passes, and the restored data is
wrong. We measured this on PostgreSQL 17, 18 and 19.

pgstash therefore leaves a marker in the server after each backup: a physical
replication slot named `pgstash_<server>_<backups>`. It reserves no WAL. Only
backups named in it can become parents. `pg_basebackup` never copies slots, so a
restored server has no marker and needs a full backup first. A disk snapshot
brings back the marker of its time.

This relies on the slot being rolled back together with the data. If you replace
the files of a data directory yourself, don't keep the old `pg_replslot`.

To remove pgstash from a server, drop the slot:

```sql
select pg_drop_replication_slot(slot_name) from pg_replication_slots
 where slot_name like 'pgstash\_%' and not active;
```

A full backup that takes long doesn't hold up the others. They go on with the old
chain until the new full backup is published, and then move to that one.

A backup restores the state at its end, which is `ended_at`. That is why the newest
backup is the one that ended last, even if a smaller one began after it.

## Which backups are deleted

Once a day, pgstash deletes backups that are older than the configured time plus
one day. All of these stay:

- every backup that a remaining one needs
- the newest usable backup of each class, however old it is
- physical backups, if no new one has arrived for 3 days. For dumps it is 10 days
- everything for 7 more days, if new backups arrive again after a break of more than
  10 days. The server may have been set up again and may still be empty
- all physical backups, if one has a manifest that pgstash can't read, for example from a
  newer version

Age is measured with the clock of the storage service, not of the server.

`manifest.json` is deleted first, so a deletion that was interrupted leaves no
backup that looks complete. If storage refuses because of a bucket lock, the next
run tries again.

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
version. Download the objects of one backup into an empty directory, then:

```sh
mkdir -m 700 data
cat base.tar.zst.age.*        | age -d -i key.txt | zstd -d | tar -x -C data
cat pg_wal.tar.zst.age.*      | age -d -i key.txt | zstd -d | tar -x -C data/pg_wal
cat backup_manifest.zst.age.* | age -d -i key.txt | zstd -d > data/backup_manifest
pg_verifybackup data
```

That is all for a full backup. For an incremental one, do the same for each of its
`ancestors`, every one in its own directory. Then combine them, oldest first:

```sh
pg_combinebackup 1/data 2/data -o combined
pg_verifybackup combined
```

Don't skip `pg_verifybackup` on the parts. `pg_combinebackup` doesn't notice
damaged blocks.

For a `dump`, decrypt every file with `age` and load `globals.sql` with `psql`. Then
load the databases with `pg_restore --create -d template1`, using the same or a
newer PostgreSQL version. Always name the new server with `-h`, `-p` and `-U`. Without
them, the programs may connect to a live one.

The configuration files from outside the data directory, if the last backup has them:

    cat config.tar.zst.age.* | age -d -i key.txt | zstd -d | tar -x -C somewhere-else

Before you start PostgreSQL on a restored data directory, read its `postgresql.conf` and
`postgresql.auto.conf`. They come from the original server and may point to
its data directory, archive command or primary.
