<p align="center">
  <img src="assets/hero.svg" alt="pgstash: PostgreSQL backups that stay out of your server's way" width="100%">
</p>

<p align="center">
  <img src="https://img.shields.io/badge/status-alpha-f2a600" alt="Status: alpha">
  <img src="https://img.shields.io/badge/PostgreSQL-17%20%7C%2018%20%7C%2019-336791?logo=postgresql&logoColor=white" alt="PostgreSQL 17, 18 and 19">
  <img src="https://img.shields.io/badge/storage-R2%20%7C%20S3-257de0" alt="Storage: R2 and S3">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-0aac23" alt="License: Apache 2.0"></a>
</p>

**pgstash** backs up PostgreSQL to Cloudflare R2 or S3 every 30 minutes, and restores it from a terminal UI. Each backup sends only the blocks that changed. Nothing keeps running in between.

> [!IMPORTANT]
> **This is an alpha. Don't make it your only backup.** Scheduled full and incremental backups, `pg_dump`, alerts, restores and the terminal UI work and are tested against PostgreSQL 17, 18 and 19, but nobody has used them in production yet. The commands and the storage format can still change.

<p align="center">
  <img src="assets/tui.gif" alt="The terminal UI: the status of two PostgreSQL servers, picking a point in time, restoring it, and the settings" width="88%">
</p>

## Install

On the Linux machine that runs PostgreSQL, in Docker or not:

```sh
curl -fsSL https://raw.githubusercontent.com/ankasoft/pgstash/main/install.sh | sudo sh
sudo pgstash
```

The first line installs one program and an example configuration, and the second opens the setup. Nothing is backed up before you finish it. Run the first line again to upgrade. To read [the script](install.sh) before it runs, download it first.

Create your keys on another computer, with `age-keygen -o key.txt` from [age](https://github.com/FiloSottile/age), or with `pgstash keygen key.txt` on Linux. Keep the private key away from the server. Without it, nobody can open the backups, and neither can you.

## Why another backup tool?

Good PostgreSQL backup tools exist. We wanted these four things in one of them:

| | |
|---|---|
| 🪶 **Light on the server** | A systemd timer starts the job, and the process exits when it is done. The backup process has its own CPU, memory and disk speed limits. |
| 🧱 **Small, frequent backups** | Uses the incremental backup built into PostgreSQL 17 and later. No WAL archiving to set up. |
| 🔐 **A server that can't read its own backups** | Only the public key lives on the server. Someone who breaks in can't decrypt what is in the bucket. |
| 🛟 **Restore as a first-class feature** | Pick a point in time from a list, see how much disk it needs, and pgstash starts the copy, reads every table and leaves your live database alone. |

## How little work is it?

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/cpu-dark.svg">
  <img src="assets/cpu-light.svg" alt="CPU seconds per backup: pg_dump with gzip 3.32, pg_dump with zstd 1.17, full physical backup 0.65, incremental backup 0.13" width="100%">
</picture>

In this test an incremental backup used about **25 times less CPU** than a default `pg_dump`, and produced 7 MB instead of 62 MB.

This is a small synthetic database in a container, measured with PostgreSQL's own tools. Your numbers depend on how much data changes between backups. We have not yet measured databases of hundreds of gigabytes.

## How it compares

| | **pgstash** <br><sub>alpha</sub> | [Databasus](https://github.com/databasus/databasus) | [pgBackRest](https://pgbackrest.org) | [WAL-G](https://github.com/wal-g/wal-g) | [pg_back](https://github.com/orgrim/pg_back) | [dbk](https://github.com/tanzid64/tui-db-manager) |
|---|:---:|:---:|:---:|:---:|:---:|:---:|
| **Interface** | Terminal UI, CLI | Web UI | CLI | CLI | CLI | Terminal UI, CLI |
| **Runs without its own always-on service** | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **Incremental backups** | ✅ | ✅ | ✅ | ✅ | ❌ | ❌ |
| **`pg_dump` backups** | ✅ | ✅ | ❌ | ❌ | ✅ | ✅ |
| **Public-key encryption** | ✅ | ❌ | ❌ | ✅ | ✅ | ✅ |
| **Built-in scheduling** | ✅ | ✅ | ❌ | ❌ | ❌ | ✅ |
| **Restore** | Pick from a list | Guided steps | Command | Command | Manual, with `pg_restore` | Pick from a list |
| **Recovery to any second (PITR)** | Later | ✅ | ✅ | ✅ | ❌ | ❌ |
| **Automatic restore tests** | ✅ <br><sub>on another machine</sub> | ✅ | ❌ | ❌ | ❌ | ❌ |

<sub>Taken from each project's documentation in December 2026. ❌ means the feature is not offered, or we found no mention of it there. Something wrong or out of date? Please open an issue.</sub>

### Pick something else if

- **You can't lose more than a few minutes of data.** Use pgBackRest, WAL-G or Databasus. With pgstash, expect to lose up to 30 to 60 minutes.
- **You want a web dashboard for many servers.** Use Databasus. pgstash manages only the machine it is installed on.
- **You run PostgreSQL 16 or older**, or use extra tablespaces. pgstash supports neither.
- **You need proven backups today.** pgstash is an alpha. pgBackRest and WAL-G have years of use behind them.

## How it works

```mermaid
flowchart LR
    T([systemd timer]) --> B["pg_basebackup<br/>--incremental"]
    U(["Terminal UI / CLI"]) --> B
    PG[(PostgreSQL<br/>Docker or native)] --> B
    B --> Z[compress<br/>zstd] --> E[encrypt<br/>age public key] --> S[("R2 / S3<br/>with deletion lock")]
    S -. your private key .-> V[verify every part] --> C[combine] --> O[start a copy and<br/>read every table]
```

Backups form a short chain, so each one stays small:

| Layer | Contains changes since | Kept for |
|---|---|---|
| Weekly full | everything | 40 days |
| Daily | the weekly full | 28 days |
| Every 4 hours | the daily | 7 days |
| Every 30 minutes, or 15 | the previous backup | 2 days |

A daily or weekly `pg_dump` can be added, and is kept for 7 days. Use it to restore a single table or move to another PostgreSQL version.

Restoring takes at most 10 parts, or 18 with 15-minute backups. pgstash finds and downloads them for you.

You turn on the [deletion lock](#protect-backups-from-deletion) in your bucket. Even someone with the server's storage credentials can't delete locked backups early.

**In Docker**, the work runs in a separate short-lived container with its own limits, not inside your PostgreSQL container. **On a native install**, it runs as a systemd service.

## Built around restores that go wrong

We tried to break restores before writing the tool. These cases shaped the design:

| What we saw | What pgstash does |
|---|---|
| One damaged byte in an older backup passed `pg_combinebackup` without an error. | Verifies every part **before** combining. |
| A restored copy with its original Debian-style config opened the **live** data directory. | Starts the copy with a config it generates itself, never the one from the backup. |
| `pg_restore -l` reported a cut-off dump as fine. | Never counts it as verification. |
| A restored tablespace went back to its **original** path at startup. | Refuses servers with extra tablespaces for now, and checks before every backup. |
| A server put back from an older backup accepted an incremental backup that didn't fit. Every check passed, and rows were missing. | Marks each backup in the server itself, and builds only on backups that are part of its history. |
| A killed `pg_dump` in a shell pipeline still returned success. | Checks every step, and publishes a backup only when all of them succeed. |

## Your backups outlive this tool

Backups use standard formats: PostgreSQL's own backup files, `zstd` and [`age`](https://age-encryption.org). You can [restore them by hand](docs/format.md#restoring-without-pgstash), without pgstash.

pgstash sends no telemetry.

## Roadmap

- [x] Research, design and early tests on PostgreSQL 17, 18 and 19
- [x] Back up to a real bucket and restore on an empty machine
- [x] Incremental chain, `pg_dump`, compression choices
- [x] Scheduling, retention, alerts and a one-line installer
- [x] Terminal UI
- [x] First alpha release
- [ ] **First stable release**
- [x] Automatic restore tests
- [ ] Continuous WAL archiving for point-in-time recovery
- [ ] More places to store backups:
  - [ ] SFTP
  - [ ] Local disk or NAS
  - [ ] Azure Blob Storage and Google Cloud Storage
  - [ ] FTP, with TLS (FTPS) recommended
- [ ] A second copy in another location, so one lost account doesn't cost you every backup

Backups are encrypted before upload on every storage type. Protection against deletion depends on the storage: SFTP and FTP have no equivalent of a bucket lock.

## Build it yourself

You need Go and Docker.

```sh
go build -o pgstash ./cmd/pgstash
./pgstash keygen key.txt                      # prints the public key
cp config.example.toml config.toml            # then edit it
./pgstash check --config config.toml
./pgstash backup production --config config.toml                  # full
./pgstash backup production --config config.toml --class daily    # changes only
./pgstash backup production --config config.toml --class dump     # pg_dump
./pgstash restore production --config config.toml \
    --key key.txt --to ./restored --docker-image postgres:18
```

Run the tests with `go test ./...`. The end-to-end tests start their own PostgreSQL servers in Docker: `go test -tags integration ./test/integration`.

How backups are stored, and how to restore them without pgstash, is described in [docs/format.md](docs/format.md).

### The terminal UI

Run `sudo pgstash` without a command. On a new machine it offers two things:

- **Set up backups.** It finds the PostgreSQL servers in Docker and on the machine, and asks where the backups go and who can open them. It shows every SQL statement before it runs anything, and nothing changes before the last page. PostgreSQL never sees the new role's password, not even in its log.
- **Restore from storage.** For the day the old server is gone: you need the storage access and your private key, nothing else.

Later it shows whether your backups are fine, takes one now, restores, changes settings and tests them. Restores run on their own: you can close the terminal and look again later. Everything the UI does is also possible from the command line, and nothing keeps running when you leave it.

### Scheduled backups

```sh
sudo pgstash schedule on      # tests everything first, then starts the systemd timer
sudo pgstash status           # last and next backups; fails if something is wrong
sudo pgstash schedule off
journalctl -u pgstash         # what happened
```

The timer starts pgstash every 15 minutes. If nothing is due, it reads a few small local files and exits. Without systemd, use cron:

```
*/15 * * * * root /usr/local/bin/pgstash run 2>&1 | logger -t pgstash
```

Not included in physical backups:

- The content of `UNLOGGED` tables, which PostgreSQL leaves out. `pgstash status` names the databases that have some. Add a dump if you need it.
- TLS certificates and keys, and anything else outside the data directory. Since v0.1.1-alpha, configuration files such as those in `/etc/postgresql` are included. A restore puts them in a directory of their own, `config.from-backup`, and doesn't use them.

A full backup is the only one that puts real load on the server. It is taken at night only, and small backups go on meanwhile. It reads at most 25 MB/s, so that the database stays fast:

| Database | Reading at 25 MB/s |
|---|---|
| 10 GB | 7 minutes |
| 100 GB | 1 hour 10 minutes |
| 300 GB | 3 hours 30 minutes |

You can change the limit in the settings, or with `max_rate`. If you raise it, put `spool_dir` on another disk than the database: writing the backup there disturbs the database more than reading it.

Failures are reported by Telegram or webhook: once when a problem starts, once a day while it lasts, and when it is solved. A machine that is down can't report anything. Set `ping_url` to a service such as [Healthchecks](https://healthchecks.io), which notices when backups stop.

### Test whether backups can be restored

A backup that was never restored is only a hope. `pgstash drill` restores the newest one on a **second Linux machine with Docker**, reads every value, checks the B-tree indexes, and deletes the copy again. It doesn't put any load on the database server, and it isn't offered there: it needs a private key, about 2.6 times the size of the database on disk (more if a lot changes), and time.

On the second machine, install pgstash and create a key only for this:

```sh
sudo pgstash keygen /etc/pgstash/test-key.txt    # prints the public key
```

Add the public key to `public_keys` on the database server. It opens only backups that were taken after that, so run `sudo pgstash backup production` there, or wait for the next weekly full backup. Then write this into `/etc/pgstash/config.toml` on the second machine:

```toml
[storage]
endpoint = "https://ACCOUNT_ID.r2.cloudflarestorage.com"
bucket = "my-backups"
access_key_id = "..."                                     # may only read
secret_access_key_file = "/etc/pgstash/secret-access-key" # chmod 600

[notify]                                                  # as on the database server

[[drill]]
server = "production"                                     # its name on the database server
key_file = "/etc/pgstash/test-key.txt"
# day = "monday"
# at = "12:00"
# work_dir = "/var/lib/pgstash-drill"
# docker_image = "postgis/postgis:18-3.6"                 # if postgres:VERSION lacks an extension or language
# cpus = 2
# min_free_gb = 10
# ping_url = "https://..."                                # requested after every test that passed; tells you if tests stop
```

```sh
sudo pgstash check          # can it start?
sudo pgstash drill          # one test now
sudo pgstash schedule on    # one every week
sudo pgstash status
```

You get a message after each weekly test. `pgstash drill` ends with status 0 if the backup is good, 1 if it is bad, and 2 if the test could not be done, for example because the disk is too small. It also fails if the newest backup is damaged or more than a day old.

A test that passed says in a note what it could not check: databases that don't allow connections, indexes with a function that doesn't work any more, and some indexes if the Docker image sorts text differently from your server. Error messages of PostgreSQL can contain data, so they are never sent. Names of databases are. You find them on the second machine with `sudo pgstash status`.

**This machine can read all your backups. Protect it like the database server**, and use an encrypted disk: the restored data is on it during the test. Give it storage credentials that can only read, so that nobody can delete backups from there.

No second machine? Rent one for an hour now and then, and run `pgstash drill production --key key.txt`. The configuration then needs only its `[storage]` section.

A test can't tell whether the data is the *right* data, only that it is complete and readable.

### Protect backups from deletion

pgstash deletes backups that are [no longer needed](docs/format.md#which-backups-are-deleted), so its access key has to be able to delete. A bucket lock keeps that key from deleting anything too early. On Cloudflare R2, open the bucket's settings and add one lock rule for each prefix. If you set `prefix` in the configuration, put it in front:

| Prefix | Lock for |
|---|---|
| `full/` | 40 days |
| `daily/` | 28 days |
| `hourly4/` | 7 days |
| `frequent/` | 3 days |
| `dump/` | 7 days |

Don't lock the whole bucket, and don't lock anything for longer than it is kept. Then test it with `pgstash check --locks`.

R2 also refuses to cancel an unfinished upload in a locked place. A backup that is interrupted while uploading can therefore leave up to 4 GiB behind that you don't see as a file. By default, R2 removes unfinished uploads after 7 days. We have not confirmed yet that it does so under a lock.

On AWS S3, Object Lock works on versions of an object, and its default time applies to the whole bucket. Deleting only hides a locked object, so `check --locks` can't see the lock there. Add a lifecycle rule that removes old versions, and one for unfinished multipart uploads (R2 removes those by itself after 7 days). We have not tested this on AWS yet.

## Security

Found a way to read, delete or fake backups? Please [report it privately](SECURITY.md), not in an issue.

## Contributing

The most useful help right now is experience. If a PostgreSQL restore has ever failed on you, [open an issue](https://github.com/ankasoft/pgstash/issues) and tell us what happened.

## License

[Apache 2.0](LICENSE)

<sub>PostgreSQL is a trademark of the PostgreSQL Community Association of Canada. pgstash is an independent project.</sub>
