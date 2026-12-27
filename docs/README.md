# thunderbird-cli documentation

These pages are the manual for `tb`, the command-line tool that searches, reads and sends the
mail in your existing Thunderbird or Betterbird profile. The [project README](../README.md) is
the short introduction; start here once you want the detail.

## Using it

- [Installing, updating and checking what a machine can do](installing.md): the install script,
  updates, building from source, prerequisites and what each platform supports. Read it first.
- [Searching and reading mail](searching-and-reading.md): `tb q`, the short commands, finding a
  fresh reply, and reading whole threads. For everyday use.
- [Sending, replying and checking sent mail](sending.md): composing, sending without a window,
  replying in a thread, exit codes, `sentcheck`, `authcheck` and moving mail out of Junk.
- [Profiles, accounts and configuration](accounts-and-configuration.md): how profiles are found,
  how full each account is, storing a password, what `tb` writes, and every environment
  variable.
- [Using tb from scripts and coding agents](scripts-and-agents.md): JSON output, example agent
  instructions and habits that keep automated searches honest.
- [Troubleshooting](troubleshooting.md): NSS errors, empty searches, `--sync` failures and
  uncertain sends.

## How it works

- [How tb stores and refreshes mail](storage-and-sync.md): the cache backends, `fetch` and
  `--sync`, asking the server whether local mail is current, why `tb` fails rather than answer
  from stale data, and a systemd timer.

## Working on it

- [Building and testing tb](development.md): building a checkout, the test suite and installing
  your build.
- [tests/README.md](../tests/README.md): what the test runner checks and the variables it reads.
- [PLAYBOOK.md](../PLAYBOOK.md): short practice drills.
- [CHANGELOG.md](../CHANGELOG.md): what changed in each release.
