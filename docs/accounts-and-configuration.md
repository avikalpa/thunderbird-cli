# Profiles, accounts and configuration

Most people need none of this on the first day: `tb` finds your mail profile and reuses the accounts and identities already configured there. Come here when it picks the wrong profile, when an account cannot send, or when you want the cache somewhere else.

## How tb finds your profile

`tb` looks for a Thunderbird or Betterbird profile root in this order. Among the last three it
prefers the first that contains a `profiles.ini`, and otherwise takes the first directory that
exists:

1. The directory in `THUNDERBIRD_HOME`
2. `~/.var/app/eu.betterbird.Betterbird/.thunderbird` (Betterbird installed with Flatpak)
3. `~/.var/app/org.mozilla.Thunderbird/.thunderbird` (Thunderbird installed with Flatpak)
4. `~/.thunderbird`

A root can hold several profiles. List them, then pass the one you want to any command with
`--profile`, which accepts a profile name or a path:

```bash
tb mail profiles
tb mail folders --profile default
```

## How accounts and identities are used

Your accounts stay in the mail client. `tb` reads the identities defined in the profile's
`prefs.js` and the credentials saved alongside them, and uses those to read and send. When a
command takes `--account` (or its short form `--ac`), it filters by the account's email address.
When a send takes `--from`, `tb` finds the identity with that address and sends through it. It
never creates or edits an account.

## How full each account is

A full account starts refusing mail without any warning on your side. `tb mail quota` asks each
IMAP account's server how much is used and sizes the mailboxes, so you can see whether deleting
mail would help at all:

```bash
tb mail quota                                   # every IMAP account in the profile
tb mail quota --account ops@example.com         # one of them
tb mail quota --account ops@example.com --breakdown --top 20
tb mail quota --json
```

The report shows the server's quota and the size of All Mail, Trash and Spam. A server without
an All Mail folder gets every folder counted once instead. Where the quota is shared with other
services, as Google's is with Drive and Photos, the report says how much is used outside the
mailboxes; `tb` cannot see what that part consists of. Some servers report no quota at all, and
the report says so. `--breakdown` adds senders, years received, attachment types and the largest
messages. It reads the headers and structure of every message, so it is much slower than the
plain report: about a minute for ten thousand messages on a quick server, and well over twenty
minutes for fifty thousand on a slow one. The quota is printed as
soon as the server answers and each mailbox size as it is known, and `--breakdown` reports on
stderr which folder it has reached, so an interrupted run still shows how full the account is.
Accounts are read one after another. With `--json` the document is written at the end; before a
breakdown the same headline figures also go to stderr.

The command only reads. It opens mailboxes with `EXAMINE`, so it deletes, moves and marks
nothing. It exits 1 if an account could not be reached or signed in to, and 3 if a figure is
missing, such as a Spam mailbox the server does not have. It signs in with the credentials
already in the profile, so it needs a Linux build with NSS.

## Storing a password tb can send with

The passwords in a profile's `logins.json` are encrypted against that profile's own `key4.db`,
so they cannot be copied from one profile to another. Migrating to a new profile can therefore
leave an account whose password lived only in the old profile unable to send or sync until the
password is stored again. `tb mail credential set` stores it for you:

```bash
tb mail credential set --scheme imap --host mail.example.com \
    --username ops@example.com --password-stdin
tb mail credential list
```

`--scheme` is `imap` (the default), `smtp`, `pop3` or `mailbox`. Prefer `--password-stdin` over
`--password`, because it keeps the password out of the process list and your shell history.
`tb` backs up `logins.json` before writing, encrypts with the profile's own key, and reads the
credential back to verify it before reporting success. `credential list` shows which hosts have
stored credentials and never prints the secrets. Storing credentials needs a Linux build with
NSS.

## What tb writes, and what it leaves alone

The profile belongs to your mail client, so `tb` treats it as read-only during search and
reading. In normal use it writes only to:

- the cache backend you configured (see [How tb stores and refreshes mail](storage-and-sync.md))
- temporary, isolated copies of the profile, when sending has to fall back to the mail client's
  composer
- the optional legacy `.tb-index.json` file, and only if you explicitly run `tb mail index`

It does not rewrite your live mbox files, `.msf` index files, Thunderbird's SQLite files or
`prefs.js` while searching. The commands that do change things are the ones you ask for:
`--sync` runs the mail client so it can download mail, `tb mail credential set` writes to
`logins.json`, and `tb mail move` moves a message on the server.

## Settings in the environment

Every setting is an environment variable. `tb` also reads a `.env` file, from the current
directory first and otherwise from beside the binary or the directory above it. A value already
set in the environment wins over the file.

| Variable | What it controls |
| --- | --- |
| `TB_STORE` | Cache backend: `sqlite` (the default) or `postgres` |
| `TB_SQLITE_PATH` | Explicit path for the SQLite cache file |
| `TB_PG_DSN` | PostgreSQL connection string, used when `TB_STORE=postgres` |
| `THUNDERBIRD_HOME` | Explicit profile root, overriding discovery |
| `THUNDERBIRD_BIN` | Explicit Thunderbird or Betterbird binary for `--sync` |
| `THUNDERBIRD_FLATPAK_ID` | Explicit Flatpak app id for `--sync` |
| `TB_SYNC_TIMEOUT` | How long `--sync` lets the mail client fetch (default `90s`) |
| `TB_AUTO_REFRESH_MINUTES` | Refresh the cache when it is older than this (default `10`; `0` disables) |
| `TB_JSON` | `1` forces JSON output |
| `TB_VERBOSE` | `1` lists every skipped folder instead of a one-line summary |
| `XDG_STATE_HOME` | Base directory for the default cache location |

## See also

- [How tb stores and refreshes mail](storage-and-sync.md) for the cache backends and `--sync`
- [Sending, replying and checking sent mail](sending.md) for how identities are used to send
- [Installing](installing.md) for the NSS libraries credential storage needs
