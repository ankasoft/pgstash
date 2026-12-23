# Security

## Report a problem privately

Please use [GitHub's private report form](https://github.com/ankasoft/pgstash/security/advisories/new),
not a public issue. Only the maintainers can read it.

Tell us the version (`pgstash version`), what someone could do, and how to try it. Please
leave out real passwords, private keys and data.

We are most interested in ways to:

- read backups without a private key
- get at the storage credentials, a private key or a database password through pgstash
- gain more rights on the machine, for example as the `postgres` user
- make a restore run commands from the backup, or touch a live server
- make a damaged or incomplete backup look fine

## Supported versions

Only the [newest release](https://github.com/ankasoft/pgstash/releases) gets fixes. pgstash is
an alpha: it has not had an independent security audit.

## Known limits

These are by design:

- Someone with root on the database server can read the live database and the storage
  credentials. They can also delete backups, unless your bucket has a
  [deletion lock](README.md#protect-backups-from-deletion).
- Backups are encrypted, but not signed. Anyone with the public key and write access to the
  bucket can add a backup that opens normally. pgstash therefore never starts a restored server
  with configuration from the backup.
- Some details are [readable in the bucket](docs/format.md#manifestjson) without a key, such as
  server names, times, sizes and the PostgreSQL version.

## Check a download

GitHub builds the releases from the tagged source code and signs a statement about it:

```sh
gh attestation verify /usr/local/bin/pgstash --repo ankasoft/pgstash
```
