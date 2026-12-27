# Searching and reading mail

You half-remember a phrase from a message three years and four accounts ago. `tb q` takes the phrase, searches every account and folder, ranks the results and prints the exact command to open each one.

## Starting with `tb q`

`tb q` is the place to start, whether you are a person or a script. It searches every account
and folder, including Junk and Trash, which it ranks below real mail. It refreshes the cache if
the cache is stale, ranks the results by relevance, and if nothing matches it widens the search
by itself and tells you which strategy found the answer. `tb ask` is the same command.

```bash
tb q "billing dispute"
```

Every result carries the exact command that opens it, so you never have to build a `tb read`
line by hand.

### Common searches in one call

Most questions that would otherwise take several commands fit in one `tb q` call:

```bash
tb q --today --important                                        # what needs attention today
tb q "billing dispute" --thread --body                          # the whole conversation, with bodies
tb q "electricity bill" --since 2019-07 --till 2019-07 --body   # one month, amounts included
tb q "invoice" --from billing@example.com --attachments         # by sender, with attachment names
```

`--since` and `--till` accept `YYYY-MM-DD`, `YYYY-MM`, `today`, `yesterday`, or an offset such
as `7d`, `24h` or `3mo`. `--till` is inclusive, so `--since 2019-07 --till 2019-07` means the
whole of July 2019.

`--important` ranks messages by mailing-list headers, automated senders, whether you are in
`To` or `Cc`, whether the message belongs to a thread you are part of, and deadline words. It
prints an `importance_why` field for every message so you can check the ranking rather than
trust it.

### Output for people and for programs

When its output goes to a terminal, `tb q` prints readable text. When it goes to another program
it prints JSON, and every result includes the command to read it:

```json
{
  "message_id": "<...@helpdesk.example>",
  "subject": "Re: [Ticket 13421571] billing dispute ...",
  "date": "2026-07-23T11:07:51Z",
  "read": "tb read --message-id '<...@helpdesk.example>' --profile 'default-release'"
}
```

Run the `read` line as printed. It names the profile that was searched, so a hit in another
profile opens too. The sender chooses the Message-ID and it can hold `$`, quotes or backticks,
so `tb` quotes it for the shell. On Windows, where cmd.exe and PowerShell share no quoting for
such values, the line carries them base64-encoded as `--message-id-b64` (and `--profile-b64`).
When you type an ID yourself, put it in single quotes, or in double quotes in cmd.exe.

With `--body`, a message with no body to include carries a `body_missing` field that says why:
the mail file holds only its headers, it has no plain-text or HTML part, or the search index
still lists a message that `tb` did not find in the folder it records. In the last case `tb read`
checks only the other folders whose size or modification time changed since indexing and skips
unchanged ones. If a changed folder now holds a live copy of the message, `tb read` prints it with a note
naming both folders and how many folders were skipped. If no live copy exists but a folder file
still holds a record marked deleted and not yet compacted (`X-Mozilla-Status` bit `0x8`),
`tb read` prints that stored message labelled as deleted and not yet compacted (for
`--message-id`, `--query`, and `--thread`). This is decided per message: with `--query` and a
`--limit` above 1, live matches come first and deleted messages with no live copy fill the rest of
the limit. When no folder file holds the message at all, it prints the headers and the
index's lower-cased search text under `message no longer in mailbox; indexed text follows` along
with the folder counts (noting when unchanged skipped folders were not checked, because another
copy in a skipped folder would not be seen). That text helps you see what the message said, but it is not the stored
message. A rebuild that prunes (`tb mail fetch --prune`, or `tb search --full-rescan`) removes
such index entries, so save anything you need from them first.

Results also carry their scope: the profile, account, folders searched and the age of the cache.
An empty result therefore tells you where `tb` looked, so "no matches" is never confused with
"searched the wrong mailbox". `--text` forces human output, `--json` forces JSON, and setting
`TB_JSON=1` forces JSON wherever `tb` can produce it.

### Options for `tb q`

| Option | Meaning |
| --- | --- |
| `--profile` | Profile name or path |
| `--account`, `--ac` | Restrict to one account. Any of its addresses works: the login, the primary identity or an alias identity. An address that names no account is an error listing the accounts that exist |
| `--limit` | Maximum results (default 10) |
| `--since`, `--till` | Date bounds, in the formats above |
| `--today` | Shorthand for `--since today` |
| `--from` | Only messages whose From contains this text |
| `--important` | Rank by importance instead of relevance |
| `--thread` | Expand the top hit into its whole conversation, oldest first (see below) |
| `--body` | Include message bodies, so no follow-up read is needed |
| `--body-chars` | Maximum body characters per message (default 4000) |
| `--attachments` | List each message's attachments |
| `--include-noise` | Do not rank Trash and Junk copies lower |
| `--no-refresh` | Do not launch the mail client to sync. Mail already on disk is still indexed before the search, so a message the client has stored is never missed |
| `--json`, `--text` | Force JSON or human output |

### What `--thread` counts as a conversation

`tb q --thread` collects the messages that share the top hit's subject and
then asks their reply headers (`In-Reply-To`, `References`) which of them belong
together. Only those are returned as the thread. A shared subject proves
nothing by itself, because automated mail repeats it across unrelated matters.

- The others are listed under `same_subject`, not as results. A reply from a
  client that writes no reply headers lands there too, so read that list before
  concluding that nobody answered.
- When nothing is linked to the top hit, the results stay the ordinary search
  matches and a note says they are not one conversation.
- A reply whose subject was changed is not looked for.
- A thread longer than `--limit` keeps the message that matched and the newest
  others, and a note says how many were left out. `same_subject` is capped by
  `--limit` too.
- An index built before tb stored reply headers lists real replies under
  `same_subject`. `tb mail fetch --full` reads the headers again.

### What an empty result means

Every `tb q` result states what it covered, so an empty answer can be trusted
or not on evidence rather than on hope. JSON output carries:

- `outcome`: `match`, `no_match` (nothing matched and coverage is verified),
  or `coverage_unverified` (nothing matched, and tb cannot vouch that it saw
  all mail in scope).
- `coverage`: the folders in scope, how many are indexed up to their current
  contents, any `stale_folders`, what the call did to the index (`ingest`),
  whether the local store is known to be in step with the server
  (`server_sync`: a running mail client, a sync that worked, or why not), and
  the `reasons` for any unverified state.
- `coverage.folders_with_unreadable_messages`: folders in scope holding mail
  that is on disk but cannot be parsed, with `unreadable_messages` and
  `unreadable_bytes` for each. No search can find those messages, so coverage is
  not `verified` while any are listed. See
  [Troubleshooting](troubleshooting.md#tb-says-messages-could-not-be-read).
- `coverage.folders_without_bodies`: folders in scope listing messages whose
  bodies are not all on disk, with `messages`, `problem` (`no_bodies` or
  `not_kept_offline`) and `marked_for_offline_use` for each. Those messages
  were not searched, so coverage is not `verified` while any are listed, and
  `coverage.next` is the command that reports and fetches them. See
  [Troubleshooting](troubleshooting.md#tb-says-folders-list-messages-without-bodies).
- `outside_window`: when a date-bounded search has no hit inside the window,
  the nearest matches outside it. They are context, never results, and never
  counted.

`tb q` exits **3** when nothing matched and coverage is unverified. A watcher
should branch on `outcome` or on that exit code, never on `count` alone:

```bash
tb q --from school.example --since 2026-01-09 --json ""
case $? in
  0) : ;;                    # match, or a verified no_match: read "outcome"
  3) echo "cannot tell: coverage unverified" ;;
  *) echo "query failed" ;;
esac
```

## Listing, reading and searching with the short commands

The `tb mail ...` subcommands are the full interface. For everyday use there are short forms
that cover most of it:

```bash
tb list --limit 20 --raw
tb list INBOX --account ops@example.org --limit 20 --raw
tb tail --account ops@example.org --limit 30 --raw --ignore-folder junk,trash
tb head --account ops@example.org --limit 10 --raw
tb read --message-id '<message-id-from-list>'
tb find --account ops@example.org --since 2026-01-01 --raw "keyword"
```

`tb list` with no folder reads the inbox, or every inbox when there are several accounts. Name a
folder when you want a specific one. `--folder` also accepts a half-remembered name, so
`--folder "acme sent"` resolves to something like `ImapMail/mail.acme-1.example/Sent Items`.
`--raw` prints plain lines instead of a table, which is easier for another program or a language
model to read.

Each short form expands to a `tb mail` command:

| Short form | Expands to |
| --- | --- |
| `tb list ...` | `tb mail recent ...` |
| `tb tail ...` | `tb mail unified ...` |
| `tb head ...` | `tb mail unified --oldest ...` |
| `tb read ...` | `tb mail show ...` |
| `tb find ...` | `tb mail search ...` |
| `tb search ...` | `tb mail search ...` (the older shorthand, still supported) |

The full `tb mail` form works the same way when you need it, for example to move a message
you found in a listing:

```bash
tb mail move --account ops@example.org --source-mailbox Junk --dest-mailbox INBOX --message-id '<message-id-from-list>'
```

`tb tail` and `tb head` give one view across every account's inbox, newest or oldest first.
`--ignore-account` and `--ignore-folder` hide noisy accounts or folders from that view.

## Finding a fresh reply: triage before keywords

When you are waiting for a reply, a delivery-status notice or an account-recovery message, do
not start with a narrow keyword search unless you already know the exact sender or subject. That
is how important human replies get missed. Automated account mail often comes from one address,
and then a maintainer or support person answers from a different address under a different
subject, so a search on the first address never finds the answer.

Work in this order instead:

```bash
tb doctor
tb mail fetch --profile default --sync
tb tail --profile default --account ops@example.org --limit 30 --raw --ignore-folder junk,trash
tb list "Junk Mail" --profile default --account ops@example.org --limit 20 --raw
tb read --profile default --message-id '<message-id-from-recent>'
tb find --profile default --account ops@example.org --since 2026-01-01 --raw "keyword you learned from the fresh mail"
```

Each step has a reason. `fetch --sync` makes the local profile fresh. `tail --raw` shows every
inbox at once, so you do not have to guess which one caught the reply. Checking Junk catches a
reply the provider misfiled. Reading by `--message-id` opens exactly the message you just found.
The keyword search comes last, once you know what you are really looking for.

A real case shows why. An automated support thread started from one service address. The actual
answer arrived later from a human maintainer's address under a different subject. A keyword
search on the original service address missed it, and the sequence that found it was
`fetch --sync`, recent mail in the inbox, recent mail in Junk, then `show --message-id`.

## Reading a whole message or thread

`tb read` (or `tb mail show`) prints full messages. Reading by Message-ID is the most reliable
way once a listing has given you one. Otherwise you can match a substring of the subject, sender
or body within a folder, and `--thread` shows the whole conversation of the first match.

A conversation here is what `tb q --thread` calls one: the messages that share the subject
(ignoring `Re:` and `Fwd:`) and that reply headers link to the message that matched. They are
printed in full, oldest first. Up to 50 are printed; `--limit` changes that and `--limit 0` prints
all. A cut conversation keeps the message that matched and the newest others, and the first line
says how many were left out. Messages with the same subject that no reply header links are listed
after it, each with the command that reads it. A reply from a client that writes no reply headers
is in that list, so read it before concluding that nobody answered.

The search index chooses which folders to open, so a read usually takes seconds rather than
reading every mailbox. The messages themselves come from the mail files, and folders that changed
since they were indexed are read as well. When the index is missing, unreadable, out of date for
every folder, or lists a message that its folder no longer holds, every folder in scope is read
and the output says why. That takes longer, on a large profile more than half a minute, so give
a caller a timeout of a few minutes. One fault is not detected: an index that has silently lost
some rows of a folder that did not change. `tb mail fetch --full` rebuilds it.

```bash
tb mail show --profile default --folder INBOX --query "security review" --limit 1
tb mail show --profile default --folder INBOX --query "security review" --thread
tb read --message-id '<message-id-from-list>'
```

`tb mail show --save-attachments <dir>` writes the message's attachments into a directory.

## Your first five minutes with a profile

On a new machine, these four steps take you from nothing to reading a message. First list the
profiles `tb` found, then fill the cache from one, then search and read.

```bash
tb mail profiles
tb mail fetch --profile default --sync
tb search "invoice" --profile default --limit 20
tb search "support@company.example" --profile default --since 2026-01-01 --limit 20
tb mail show --profile default --folder INBOX --query "invoice" --thread
```

To see the folders in a profile:

```bash
tb mail folders --profile default
```

## Searching the cache with `tb search`

`tb search` (the same as `tb find` and `tb mail search`) searches the local cache. It is the
command to reach for when another tool needs stable, parseable output, which `--raw` gives you.

```bash
tb search "payment received" --profile default --limit 50
tb search "release train" --profile default --account ops@example.com --since 2026-01-01 --limit 50
tb search "security review" --profile default --limit 25
tb search "security review" --profile default --account ops@example.com --since 2026-01-01 --till 2026-03-31 --limit 25
tb search --profile default --refresh --raw "support escalation"
```

Use `--refresh` before a time-sensitive search: it ingests any folders that changed before
searching.

```bash
tb search --profile default --refresh --raw "Mail delivery failed"
```

When integrity matters more than speed, rebuild the cache first:

```bash
tb mail fetch --profile default --sync --prune --full
tb search "audit trail" --profile default --limit 100
```

| Option | Meaning |
| --- | --- |
| `--profile` | Profile name or path |
| `--folder` | Only folders whose name contains this |
| `--account`, `--ac` | Filter by account email |
| `--since`, `--ds` | Only messages on or after `YYYY-MM-DD` |
| `--till`, `--dt` | Only messages on or before `YYYY-MM-DD` |
| `--limit` | Maximum results across folders (default 25) |
| `--raw` | Plain output with no table (`--no-fancy` is the deprecated name) |
| `--refresh` | Ingest changed folders before searching |
| `--full-rescan` | Rescan everything into the cache before searching |
| `--fuzzy` | Match when all words appear, in any order |

## Searching a profile that has never been cached

If the cache for a profile is empty, `tb find` does not make you wait while it ingests the whole
profile. It scans the mailbox files directly, returns the hits, and leaves filling the cache as
a separate step you choose to run. That gets you an answer now. Run `tb mail fetch` or
`tb mail search --refresh` when you want repeated searches to stay fast.

`tb q` answers the same way when the index is empty or searching it fails, with the same filters
and ranking. The file scan cannot see encoded headers or bodies, so the result is marked
`unverified`: an empty answer from it does not show that the mail is not there.

A message without a readable date cannot be placed in a `--since`/`--till` window. When one
appears among the results, the result says so.

## See also

- [How tb stores and refreshes mail](storage-and-sync.md) for the cache, `--sync` and keeping it
  warm on a timer
- [Using tb from scripts and coding agents](scripts-and-agents.md) for JSON output and agent
  workflows
- [Troubleshooting](troubleshooting.md) when a search comes back empty
