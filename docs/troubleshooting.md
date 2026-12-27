# Troubleshooting

This page collects the problems people run into most often with `tb`, each with what it means
and what to do. Start with `tb doctor` for any problem: it checks the profile, the cache, the
runtime libraries and the sync path on the machine in front of you, and most of the answers below
begin from its report.

## `tb doctor` says the NSS runtime is missing

Direct send, credential storage, `authcheck` and `sentcheck` decrypt the secrets in your profile
with Mozilla's NSS libraries. Install the runtime libraries for your distribution and run
`tb doctor` again. On Debian and Ubuntu:

```bash
sudo apt install libnss3 libnspr4
```

## Direct send is unavailable in this build

This means the binary was built without NSS-backed secret decryption, so it cannot send directly
with your stored credentials. You have three options:

- Use the fallback, which sends through the mail client's composer in an isolated copy of the
  profile.
- Build from source on Linux with cgo enabled and the NSS development and runtime libraries
  available (see [Installing](installing.md#building-from-source)).
- Run `tb features` to see what the current build supports.

## Search is empty on a profile that obviously has mail

The cache is probably empty or out of date. Refresh the profile, then search with a forced
refresh:

```bash
tb mail fetch --profile default --sync
tb search --profile default --refresh --raw "your query"
```

An empty result names the folders it searched. If they are not the folders you expected, check
`--profile` and `--account`, or see
[How tb finds your profile](accounts-and-configuration.md#how-tb-finds-your-profile).

## `tb` says messages could not be read

```
warn: about 36 message(s) (711.2KiB) in ImapMail/imap.example.com/Trash could not be read
```

The folder file holds mail that `tb` cannot parse. The usual shape is a stretch at the start of
the file with no `From ` separator line, so there is no way to tell where one message ends and
the next begins. A single message whose headers do not parse counts too. In a stretch without
separators the number is an estimate, taken from the `Message-ID` lines in it; the byte count is
exact. Readable mail in the same folder is indexed as usual.

While such a folder is in scope, `tb q` does not report `verified` coverage, so an empty answer
exits 3.

### Put the separator lines back

```bash
tb mail recover --folder 'ImapMail/imap.example.com/Trash'
```

This changes nothing. It lists the messages it can tell apart, each with its date, sender and
subject, and any reason it cannot be sure. Read the list. Then close the mail client and run the
same command with `--apply`:

```bash
tb mail recover --folder 'ImapMail/imap.example.com/Trash' --apply
```

`--apply` only adds bytes: a separator line before each message, and a `>` before each line that
starts with `From `. It first copies the folder and its `.msf` index to
`~/.local/state/tb/recover/` (or `--backup-dir`), then replaces the folder only if removing what
it added gives back the original bytes and the reader sees the listed messages. The file keeps
its date. The output prints the command that undoes it.

It changes nothing when:

- a message boundary is in doubt (`state` is `cannot_prove`), for example headers that may be a
  copy quoted inside the message before, a MIME part that never closes, or a letter whose last
  line reads like a header (`Subject: update`) directly above the next message. After other text,
  a message is taken to start only at a line that programs write first, such as `Received:` with
  its time stamp, `Return-Path:`, `Message-ID:` or `MIME-Version:`;
- a letter may end in a header it copied, as a report about mail trouble does: the lines just
  above talk of headers or end in a colon, or more messages in the folder begin the way the block
  does without its first line than with it;
- a mail client is running for the profile, holds the profile lock, or has the folder open;
- the backup or a proof fails, or the folder changes during the run.

A partial message at the very start of the file is left where it is, and `tb` keeps reporting
it. `--apply` works on Linux only; the report works everywhere.

With the separator lines gone, a header copied onto the last line of a letter can look exactly
like the first header of the next message. If nothing around it gives it away, that line is
listed with the next message. No byte is lost, and the backup holds the folder as it was.

The client's own index does not list the recovered messages, and compacting the folder could
drop them, so keep the backup. On a local folder, **Repair Folder** then rebuilds the index from
the file.

### Or download it again

Open the folder's properties in the mail client and choose **Repair Folder**. For an IMAP folder
this downloads it again from the server, so anything the server no longer has is lost from the
local copy: copy the folder file somewhere safe first. The next `tb q` sees that the file changed
and reads it again.

If you cannot or will not repair it, name the folder, exactly as the warning prints it, in
`TB_ACCEPT_UNREADABLE` (comma-separated for several):

```bash
export TB_ACCEPT_UNREADABLE='ImapMail/imap.example.com/Trash'
```

An empty answer then reports `coverage.state` as `partial` and exits 0. The folder stays listed
in the result. It is never reported as `verified`.

One limit: a message with no separator line in the middle of a file is indistinguishable from
the body of the message before it, so `tb` cannot count it.

## `--sync` fails with "cannot sync: no GUI session in this shell"

This is expected over plain SSH when no mail client is running to join. `tb` fails on purpose:
the alternative is answering from a stale cache while looking as if it fetched fresh mail.

Check which display path is available before a time-sensitive search:

```bash
tb doctor | grep 'Sync display path'
```

Then pick one:

- Open Betterbird or Thunderbird on the desktop session. `tb` joins it automatically.
- Point `THUNDERBIRD_BIN` at a native (not Flatpak) binary, so `-headless` can be used.
- Install `Xvfb` for a temporary virtual display.
- Drop `--sync` and search the existing cache, knowing that it may be behind.

## A send printed nothing. Did it go out?

Version 3.1.0 and later print the Message-ID, the transport and whether the Sent copy was saved
for every send. If you are unsure about an older send, do not re-send because a local folder
does not show it. The local copy of a folder lags behind the server, and re-sending on that
basis has caused duplicate mail. Ask the server instead:

```bash
tb mail sentcheck --from ops@example.com --subject "the exact subject" --wait 30s
```

For sends that exit with code 3 or 4, see
[What the exit codes mean](sending.md#what-the-exit-codes-mean).

## Different shells run different versions of tb

A copy in `./bin`, another in `~/.local/bin` and a third in `/usr/local/bin` can all be on
different `PATH`s, so an SSH command and your terminal may run different builds. `tb doctor`
lists every `tb` it finds and warns when they disagree. See
[Keeping one binary on the machine](installing.md#keeping-one-binary-on-the-machine).

## Using PostgreSQL again

PostgreSQL still works. It is simply no longer required to get started.

```bash
export TB_STORE=postgres
export TB_PG_DSN='postgres://user:pass@localhost/tb_cli?sslmode=disable'
tb mail fetch --profile default --sync
tb search "invoice" --profile default
```

## See also

- [Installing, updating and checking what a machine can do](installing.md)
- [How tb stores and refreshes mail](storage-and-sync.md)
- [Sending, replying and checking sent mail](sending.md)
