# How tb stores and refreshes mail

Your mail client keeps the mail; `tb` keeps a fast search cache beside it and never takes over. The only question that matters is whether a result is fresh.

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

## Is local mail current?

A search that finds nothing is only worth something if the local copy has the mail. A file that
has not changed for a week does not settle that: a quiet account looks the same as a broken one.
`tb mail status` asks the server.

```bash
tb mail status                            # every account and folder
tb mail status --account ops@example.com
tb mail status --recent 200
```

At a terminal it prints a table per account. Piped, it answers in JSON, as the rest of `tb` does;
`--json` and `--text` force one or the other. The answer names the profile it checked and when
the index was last updated, and when something is behind, `next` is the command to run.

For every folder it prints the server's message count and newest date, the same two figures from
the search index, and how many of the folder's newest messages (50 unless `--recent` says
otherwise) the index does not have. The exit status is the short answer:

| Exit | Meaning |
|---|---|
| 0 | current: everything was compared and none of the messages looked at is missing |
| 1 | behind: at least one is missing |
| 2 | could not check: nothing missing was found, but something could not be compared |

It changes nothing. Folders are opened read-only, headers are read without marking mail as read,
no mail client is started and the index is not written. It signs in with the logins stored in the
profile, so it needs the same Linux build as direct send.

When a folder is behind, `files changed since indexing` means the client may already have the
mail, and `tb mail fetch` indexes it. Otherwise `tb mail fetch --sync` downloads it first. A folder
the client does not keep offline stays behind until the client is told to
([`tb mail offline`](troubleshooting.md#tb-says-folders-list-messages-without-bodies)).

How to read the figures:

- The index keeps one copy of each Message-ID. A folder of copies, such as a Gmail label, can
  show fewer messages than the server holds. Missing messages are therefore looked for in the
  whole profile, not only in the folder.
- Only the newest arrivals are looked for. A gap deeper in a folder is not reported here.
- The newest dates are those of the whole folder, since copied or imported mail arrives last with
  an old date. If the server will not search by date, its newest date is left out and the reason
  is given.
- A message without a Message-ID is matched by its Date. When that finds nothing, the folder is
  reported as not checked, not as current and not as behind.
- POP3 accounts, a refused sign-in and a server that cannot be reached are listed as not
  checked, with the reason.
- A profile with many folders can take a few minutes. `--account` narrows it.

## When downloaded mail goes missing

The mail client owns the mailbox files, and it can remove them, for example while it rebuilds an
account's folder list. The server still has the mail, but a search of this machine no longer
does, and nothing about an empty answer shows it.

So `tb` keeps a record of the mailbox files and their sizes beside the cache. It writes the record
before it starts the client and compares afterwards. Because the record is kept, a sync that was
killed half way, or a client that removed files while running on its own, is caught by the next
sync or search.

A folder that is gone, or has lost more than a quarter of its size and at least 64 KiB (or is now
empty), is looked at before it is reported. It is not a loss when:

| What happened | How `tb` can tell |
|---|---|
| The folder was moved | The same bytes are under another name |
| The account was removed | No configured account owns the directory |
| The folder was deleted or renamed | The server no longer lists it |
| It was compacted, or mail was deleted | The file holds every message the server does, matched by its headers, less 2% |
| A local folder was compacted | Every message not marked deleted is still there |
| Local Trash or Junk was emptied | Emptying them is routine |

Everything else is reported, including what `tb` cannot check: a server it cannot reach, a folder
it cannot match to one on the server, and a local folder that simply shrank. A server check signs
in to that account, lists and opens folders read-only, and reads nothing but message counts and
the `Message-ID` and `Date` headers. A slow server can take minutes over a large folder.

A count alone would not do. A downloaded folder can still hold messages that were deleted or moved
on the server, often with no flag to say so, and can hold one message twice. Those copies could
make up the number while live mail is gone. So each server message is looked for by its
`Message-ID`, or its `Date` if it has none. A few servers hold messages they send no headers for;
a leftover copy on disk stands for each of those.

`tb mail sync` exits 1 and names each folder. A `--sync` on a read command warns and carries on,
since the new mail did arrive. `tb q` lists the folders under
`coverage.folders_missing_downloaded_mail` and does not report `verified`, so an empty answer
exits 3. `tb search`, `tb recent` and `tb unified` print a warning.

To repair it, let the client download the folder again (open it, or use **Repair Folder** in its
properties), then run `tb mail sync`. If the loss is expected, say so once, with the folder name
exactly as printed:

```bash
tb mail store                                             # check again and list what is missing
tb mail store --accept ImapMail/imap.example.com/Archive  # stop reporting this one
```

Two limits. The record starts at the first sync or search with this version, so mail that was
already missing then is not noticed. And a sync that hands its work to a client that is already
running returns before that client has finished; what it removes later is reported by the next
sync or search.

## How tb avoids silent success

The same principle runs through the rest of the tool. Each of these is deliberate:

- A `--sync` that cannot reach a display fails instead of falling through to the old cache.
- A sync after which downloaded mail is missing fails and names the folders.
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
