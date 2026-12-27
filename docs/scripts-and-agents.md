# Using tb from scripts and coding agents

Handing a coding agent such as Codex or Claude Code access to your real inbox is useful and slightly alarming. `tb` makes it boring: output formats a program can rely on, JSON whenever the output is piped, and no writes to the mailbox while searching or reading.

## Why tb suits automation

`tb` is deterministic, works locally and shows its work. A search names the folders it read and
the age of the cache. A send prints the Message-ID and can confirm the sent copy on the server.
Those properties let a program, or an agent, check what happened instead of assuming it.

## Output a program can rely on

Start with `tb q`. When its output is piped, it prints JSON, and every result carries the
command that reads it, so an agent can go straight from a hit to the full message:

```bash
tb q "billing dispute" | jq -r '.messages[0].read'
```

The JSON object holds `messages`, a `count`, a `scope` (profile, folders searched, account,
date bounds and cache age) and, when something changed the meaning of the result, `notes`: for
example that the search was widened or the cache was stale.

`TB_JSON=1` forces JSON wherever `tb` can produce it, and `--text` forces human output. For the
older commands, `--raw` (on `tb search`, `tb list`, `tb tail` and the rest) prints plain lines
without a table, which stays stable and is easy for another tool to parse.

See [Searching and reading mail](searching-and-reading.md) for the full set of `tb q` options.

## Waiting for a sign-in code

```bash
code=$(tb wait-code --account you+signup@example.org --from noreply@example.org --timeout 90s)
```

`tb wait-code` asks the mail server again and again until a matching message arrives, and prints
only the code. It looks at mail from the last five minutes unless `--since` says otherwise. Give it
at least one of `--account`, `--to`, `--from` or `--query`. In each account it searches the inbox,
the spam folders and, on Gmail, All Mail.

Read the exit status before concluding anything:

| Exit | Meaning |
|---|---|
| `0` | A code was found and printed. |
| `1` | Every account and folder in scope was searched, and no code had arrived. |
| `2` | Something was not searched. Standard error names it, so this is never "no code". |

The command ends at about `--timeout` even if a server stops answering. A POP3 account cannot be
polled, so a wait across all accounts exits `2` on a profile that has one; name the account to
search, or use `--mode local` with the mail client running.

## Example instructions for an agent

These are worded the way you might ask an agent to do the job. They work because they tell it
to check the machine first and refresh before searching.

For Codex:

```text
Use tb on this machine to inspect Thunderbird mail. Run `tb doctor`, refresh profile `default`, then search for "support@example.org" since 2026-01-01 and return the top 10 results in raw mode.
```

For Claude Code:

```text
Use thunderbird-cli from the local checkout. Verify capabilities with `tb features`, hydrate the cache for profile `default`, then show the first full message in INBOX matching "Mail delivery failed".
```

## Habits for automated mail work

Each of these guards against a mistake an automated search makes easily:

- Start with `tb doctor`, so the agent knows what this machine can do.
- Run `tb mail fetch --sync` before a time-sensitive hunt, so it searches fresh mail.
- To learn whether local mail is current without syncing, run `tb mail status` and read its exit
  status: 0 current, 1 behind, 2 could not check.
  [What it compares](storage-and-sync.md#is-local-mail-current).
- A junk folder that is not checked for new mail appears in
  `coverage.junk_folders_not_checked`; treat an empty answer as unknown until
  `tb mail offline` has been run.
- Run `tb mail offline` after adding an account. Folders that have headers and no message
  bodies are not searched, and this lists them.
- Look at `tb mail recent INBOX --raw` and `tb mail recent "Junk Mail" --raw` before trusting a
  guessed keyword. The reply may have come from a different sender under a different subject.
- When `recent` shows the right message, open it with `tb mail show --message-id '<...>'`.
- Prefer `tb search --raw` when another tool needs stable, parseable output.
- Never report "no such mail" while a result lists `coverage.folders_missing_downloaded_mail`, or
  after `tb mail sync` exits 1 for missing mail:
  [downloaded mail has gone from this machine](storage-and-sync.md#when-downloaded-mail-goes-missing).
- Confirm an automated send with evidence in Sent, Inbox or Junk, not SMTP success alone.

[Searching and reading mail](searching-and-reading.md#finding-a-fresh-reply-triage-before-keywords)
describes a real case where following these steps found a reply that a keyword search missed.

## See also

- [Searching and reading mail](searching-and-reading.md)
- [Sending, replying and checking sent mail](sending.md), including exit codes a script should
  check
- [PLAYBOOK.md](../PLAYBOOK.md) for short practice drills
