# How tb stores and refreshes mail

This page explains the split between your mail client and `tb`: who keeps the mail, what `tb`
caches beside it, and how the cache and the profile are brought up to date. It is for anyone who
wants search to stay fast, needs fresh results on a machine with no screen, or wants to choose
the cache backend. After reading it you will know when a result is fresh, how to make it fresh,
and how to keep it that way on a timer.

## Why tb sits beside your mail client

Thunderbird and Betterbird are strong mail clients to click through, but weak tools for anything
repeatable. Running the same search again and again is slow and hard to automate. Collecting
evidence through the interface does not combine with scripts or coding agents. The credentials
in a profile are locked inside the client. Sending from a machine with no screen is awkward even
when the account is already set up. And the local mail store is too important to poke at with
one-off scripts.

`tb` addresses all of that without replacing the client. Thunderbird or Betterbird remains the
source of truth, your accounts stay where they are, and `tb` adds caching, search, reading, sync
and controlled sending on top. It does five things:

1. Discovers Thunderbird and Betterbird profiles by itself.
2. Copies mail into a fast local cache for repeated searches.
3. Reads matching messages and threads from the local mail stores.
4. Asks the mail client to sync when fresh mail is needed.
5. Sends from identities configured in the profile, when the build and machine support it.

## The cache

The mail client keeps the mail. `tb` keeps a search cache, and you choose where.

SQLite is the default. It suits one person on one machine and needs no database service. The
cache file lives under `~/.local/state/thunderbird-cli/` (or `$XDG_STATE_HOME/thunderbird-cli/`
when that is set), in a subdirectory named after a hash of the profile root, as `index-v1.db`.
To put it somewhere else:

```bash
export TB_SQLITE_PATH="$HOME/.local/state/thunderbird-cli/custom/index-v1.db"
```

PostgreSQL is supported when you ask for it, which is useful if you already run PostgreSQL and
prefer to operate that way. It is never required.

```bash
export TB_STORE=postgres
export TB_PG_DSN='postgres://user:pass@localhost/tb_cli?sslmode=disable'
tb mail fetch --profile default --sync
tb search "invoice" --profile default
```

`tb` does not depend on Thunderbird's in-progress internal database work (Panorama). An importer
or adapter for it may be added later.

## Filling and refreshing the cache

`tb mail fetch` copies a profile's mail into the cache. By default it is incremental and only
ingests folders that changed. `--sync` first asks the mail client to download new mail.

```bash
tb mail fetch --profile default --sync
tb mail fetch --profile default --account ops@example.com --folder INBOX
tb mail fetch --profile default --sync --prune --full
```

`--full` forces a full rescan instead of an incremental one, and `--prune` deletes cache entries
for this profile whose messages are no longer on disk. Use both when the cache's integrity
matters more than speed. `--max-messages N` caps how many messages are read per folder, and
`--tail N` keeps only the last N messages per folder; both default to 0, meaning all.

Searches refresh the cache by themselves when it is older than `TB_AUTO_REFRESH_MINUTES`
(default 10; `0` turns this off), so newly arrived mail that the client has already downloaded
shows up without you asking. `tb search --refresh` forces that refresh regardless of age.

## Getting fresh mail with `--sync`

`tb` reads what the mail client has already downloaded. To get mail that has arrived since, it
has to run the client briefly, and the client needs a display to run. `tb` looks for one in this
order:

1. The desktop session of the current shell.
2. The session of a Betterbird or Thunderbird that is already running. This is what makes
   `--sync` work over plain SSH, and it is the only option that works for a Flatpak install.
3. A temporary `Xvfb` display.

If none is available, `--sync` fails rather than quietly answering from the old cache. A mail
tool that answers from stale data is worse than one that fails, because you act on the answer,
so `tb` treats silent staleness as a bug. `tb doctor` tells you in advance which path applies:

```bash
tb doctor | grep 'Sync display path'
```

`TB_SYNC_TIMEOUT` caps how long the client may fetch (default `90s`). `tb mail sync` runs the
same refresh on its own, without touching the cache. Its `--timeout` overrides the default and
`--headless` forces the client's `-headless` mode:

```bash
TB_SYNC_TIMEOUT=30s tb mail fetch --profile default --sync
tb mail sync --profile default --timeout 30s
```

## How tb avoids silent success

The same principle runs through the rest of the tool. Each of these is deliberate:

- A `--sync` that cannot reach a display fails instead of falling through to the old cache.
- A sync that changed nothing says so, instead of assuming it worked.
- Empty results name the folders actually searched, so "no matches" is never confused with
  "wrong mailbox".
- A direct send prints the Message-ID and, with `--verify`, can confirm that the sent copy is in
  the server's Sent mailbox. That shows the message left; it is not proof the recipient got it.
- A reply that cannot carry its threading headers is refused rather than sent outside its
  thread.
- `tb doctor` tells you which `tb` binary a shell will actually run, and warns when copies
  disagree.

## Keeping the cache warm with a systemd timer

On a machine where search should always be fast, a systemd user timer that runs a fetch every
half hour is enough. Save the service as `~/.config/systemd/user/thunderbird-cli-refresh.service`:

```ini
[Unit]
Description=Refresh thunderbird-cli cache

[Service]
Type=oneshot
ExecStart=%h/.local/bin/tb mail fetch --profile default --sync
```

And the timer as `~/.config/systemd/user/thunderbird-cli-refresh.timer`:

```ini
[Unit]
Description=Refresh thunderbird-cli cache every 30 minutes

[Timer]
OnBootSec=2m
OnUnitActiveSec=30m
Unit=thunderbird-cli-refresh.service

[Install]
WantedBy=timers.target
```

Then enable it with `systemctl --user enable --now thunderbird-cli-refresh.timer`. Remember
that `--sync` needs a display path, so on a machine with no screen the timer works only if a mail
client is running to join or `Xvfb` is installed.

## See also

- [Searching and reading mail](searching-and-reading.md)
- [Profiles, accounts and configuration](accounts-and-configuration.md) for every environment
  variable
- [Troubleshooting](troubleshooting.md) for `--sync` failures
