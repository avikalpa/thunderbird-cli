# thunderbird-cli (`tb`)

Thunderbird is a fine place to keep ten years of email and a terrible place to search it from a
script or an SSH session. `tb` gives the Thunderbird or Betterbird profile you already have a fast,
scriptable command line:

```bash
tb q "electricity bill"                      # every account and folder, ranked
tb q --today --important
tb read --message-id '<message-id-from-the-results>'
tb q "invoice" | jq .                        # piped, it answers in JSON
```

Two things make it safe to hand to a script or a coding agent. It does not move your mail or
rewrite the profile: normal search and reading leave the mailbox, index and settings files
alone, and the only exceptions are the ones you ask for (a fetch runs the mail client to sync, and
`tb mail index` writes an optional `.tb-index.json`). And it speaks JSON whenever its output goes
to another program. It can also send and reply through the accounts you already configured, from
a machine with no screen.

## Start using it

On Linux or macOS:

```bash
curl -fsSL https://raw.githubusercontent.com/avikalpa/thunderbird-cli/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"   # the installer puts tb here
tb doctor
```

`tb doctor` checks what this machine can do and tells you what is missing. On Debian or
Ubuntu, direct sending needs `sudo apt install libnss3 libnspr4`. To build from source
you need Go 1.25 or newer: `go build -o bin/tb ./...`.

`tb q` prints, beside every result, the exact command that opens it.

## What works

- Finds Thunderbird and Betterbird profiles, including Flatpak installs, by itself.
- Searches and reads mail with no mail client running.
- Says whether local mail is current: `tb mail status` compares each account and folder with
  the server without changing anything, and tells "behind" apart from "could not check"
  ([how](docs/storage-and-sync.md#is-local-mail-current)).
- Fetches new mail by briefly running the mail client when you ask for fresh results.
- Sends and replies without opening a window for Gmail, Outlook, Yahoo and ordinary
  password-based accounts, and can confirm that the sent copy is in the account's Sent
  folder on the server. That shows the message left; it does not prove the recipient got it.
- A sync you ask for (`--sync`) fails loudly when it cannot refresh, instead of answering
  from stale mail. Searches without it may use the existing cache on purpose.

## Sharp edges

- It needs an existing profile with mail in it. It does not create accounts.
- Sending without a window, the delivery checks and `tb mail status` are Linux only. On macOS
  and Windows the release builds can search and read.
- `tb update` does not work on Windows yet; download a new release archive instead.
- Fetching fresh mail needs a desktop session, a running mail client to join, or `Xvfb`.

## Where to go next

- [docs/](docs/README.md): the full manual, one page per job: installing, searching and
  reading, sending, accounts and configuration, the storage and sync design, scripts and coding
  agents, and troubleshooting
- [PLAYBOOK.md](PLAYBOOK.md): short practice drills
- [CHANGELOG.md](CHANGELOG.md): what changed in each release
- [tests/README.md](tests/README.md): running the test suite

## License

- code: Apache-2.0
- Markdown documentation: CC BY-SA 4.0

See `LICENSE` and `LICENSE-CC-BY-SA-4.0`.
