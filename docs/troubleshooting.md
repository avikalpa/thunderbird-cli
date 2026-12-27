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

## `another process is writing the index`

```
info: another process is writing the index; waiting up to 2m0s
```

Every `tb` on a machine shares one index, and a search that finds changed folders writes them
into it first. Only one process can write at a time, so the second one waits and then carries on.
It gives up after two minutes with `index still locked by another process`; run the command again
once the other one has finished. `tb wait-code` stops waiting at its own `--timeout`, give or
take the few seconds of one attempt.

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

## `tb` says the local mail store is incomplete

```
downloaded mail is missing from 1 folder(s); searches of this profile are incomplete:
  ImapMail/imap.example.com/Archive is gone (was 12.3MiB): the server holds 410 message(s), disk holds 0
```

Mailbox files that were on disk are not there any more. Let the client download the folder again
and run `tb mail sync`. [How tb tells a loss from ordinary
housekeeping](storage-and-sync.md#when-downloaded-mail-goes-missing) also says how to accept one
that is expected.

## `tb` says folders list messages without bodies

```
WARNING: 2 folder(s) list messages whose bodies are not all on disk; this search did not
cover those: ImapMail/imap.example.com/Junk (12 listed, no bodies), ...
Next: tb mail offline
```

A mail client downloads message headers for every IMAP folder, and bodies only for folders
kept for offline use. `tb` searches the mailbox files, so a message that exists only as a
header is not searched at all, not even by its subject. Junk, Trash and Bin folders are often
left this way, and so are the folders of a newly added account. `tb` reports two cases:

- **no bodies**: the client lists messages and the folder holds nothing on disk. This includes
  a folder already marked for offline use whose download has not happened yet.
- **not kept offline**: the folder holds some mail, but the client does not fetch new bodies.

While such a folder is in scope, `tb q` does not report `verified` coverage, so an empty
answer exits 3. `tb mail offline` lists them, together with empty folders that would get
headers only and folders it leaves alone because they hold mail that is only on this computer.
It changes nothing. When a client is listening on the Marionette port it also asks it which
folders it lists ([index files with no mail](#index-files-with-no-mail)).

To fix them, the client has to mark the folders and download them. `tb` asks it to through
Marionette, the client's remote-control port, which is open only when the client is started
for it:

1. Close the mail client.
2. Start it with `betterbird --marionette -remote-allow-system-access -profile <profile dir>`
   (`thunderbird` takes the same flags).
3. Run `tb mail offline --apply`, with `--account` to limit it to one account.
4. When the downloads finish, close the client and start it again **without** those two flags.
   While they are set, any program on the computer can drive the client.

`--apply` marks every IMAP folder of the accounts in scope, empty ones included, so mail that
arrives later comes with its body, and sets junk folders to be checked for new mail. Run it again after adding an account or a server folder.
It refuses a client that has another profile open.

Counts and folder flags are what the client last saved, which can be a little behind what its
window shows. A folder whose download is part way through is not reported, because `tb` cannot
tell how many bodies are still to come.

If a folder should stay as it is, name it, exactly as the warning prints it, in
`TB_ACCEPT_HEADERS_ONLY` (comma-separated for several). An empty answer then reports
`coverage.state` as `partial` and exits 0. The folder stays listed in the result.

## `tb` says junk folders are not checked for new mail

```
WARNING: 1 junk folder(s) are not checked for new mail, so recent mail there may be
missing: ImapMail/imap.example.com/Spam-1 (not checked for new mail, not kept for offline use).
Next: tb mail offline
```

A mail client's "check all folders for new messages" passes over junk folders. New junk
reaches this computer only if the folder itself is set to be checked, and with its body only
if it is also kept for offline use. A folder the client has just recreated has neither, and
nothing else looks wrong. `tb mail offline` lists junk folders missing either setting, and
also a junk folder flagged as a saved search with no real folder beside it, which the client
never fetches into. While a folder is not checked, `tb q` does not report `verified`
coverage, and `tb wait-code` does not count it as searched in local mode.

`tb mail offline --apply`, run as described above, sets both. It names the flags through the
client's own constants, and refuses a client whose values differ from the ones `tb` reads off
the disk. Do not set folder flags from a script by number: the wrong number can turn a folder
into a saved search, after which the client makes a new, unconfigured folder beside it. `tb`
does not clear a saved-search flag.

`TB_ACCEPT_HEADERS_ONLY` accepts a junk folder by name, too.

### Index files with no mail

When a client rebuilds a folder list it can leave an index file (`Name.msf`) with no mailbox.
On disk that looks the same as a folder whose mail was never downloaded, so `tb` reports it as
one, and says when a neighbour such as `Name-1` holds mail. Only the client knows which of them
it lists. Start it with Marionette as above and run `tb mail offline`, without `--apply`: it
asks for the list, changes nothing, and reports the files the client does not list separately
(`index_files_not_listed_by_client`, with `client_asked` set). `tb` does not delete them.
Searches do not ask the client, so they go on reporting such a file until it is moved aside or
accepted by name.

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
