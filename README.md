# thunderbird-cli (`tb`)

Search, read and send the email in your Thunderbird or Betterbird from the command line.

Thunderbird is a good mail client to click through, but a poor one to script. Finding one
message across years of mail and several accounts is slow, you cannot pipe the result
into another tool, and sending a reply from a server with no screen is awkward even
though the account is already set up. I wanted all of that from a terminal without
moving my mail anywhere. `tb` reads the mail profile you already have, keeps its own fast
search cache beside it, and can send through the accounts you already configured.
Thunderbird stays in charge of your mail: normal search and reading do not rewrite the
profile's mailbox, index or settings files. The exceptions are ones you ask for: a fetch
runs the mail client to sync, and `tb mail index` writes an optional `.tb-index.json`.

## Try it

On Linux or macOS:

```bash
curl -fsSL https://raw.githubusercontent.com/avikalpa/thunderbird-cli/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"   # the installer puts tb here
tb doctor
```

`tb doctor` checks what this machine can do and tells you what is missing. On Debian or
Ubuntu, direct sending needs `sudo apt install libnss3 libnspr4`. To build from source
you need Go 1.25 or newer: `go build -o bin/tb ./...`.

Then ask it a question:

```bash
tb q "electricity bill"
tb q --today --important
tb read --message-id '<message-id-from-the-results>'
```

`tb q` searches every account and folder, ranks the results, and prints the exact command
to open each one. When its output goes to another program it prints JSON instead of text.

## What works

- Finds Thunderbird and Betterbird profiles, including Flatpak installs, by itself.
- Searches and reads mail with no mail client running.
- Fetches new mail by briefly running the mail client when you ask for fresh results.
- Sends and replies without opening a window for Gmail, Outlook, Yahoo and ordinary
  password-based accounts, and can confirm that the sent copy is in the account's Sent
  folder on the server. That shows the message left; it does not prove the recipient got it.
- A sync you ask for (`--sync`) fails loudly when it cannot refresh, instead of answering
  from stale mail. Searches without it may use the existing cache on purpose.

## Limits

- It needs an existing profile with mail in it. It does not create accounts.
- Sending without a window, and the delivery checks, are Linux only. On macOS and Windows
  the release builds can search and read.
- `tb update` does not work on Windows yet; download a new release archive instead.
- Fetching fresh mail needs a desktop session, a running mail client to join, or `Xvfb`.

## More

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
