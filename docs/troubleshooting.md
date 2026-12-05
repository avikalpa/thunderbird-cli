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
