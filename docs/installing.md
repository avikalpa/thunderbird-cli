# Installing, updating and checking what a machine can do

Getting `tb` onto a machine takes one command; knowing what that machine can actually do with it takes one more, `tb doctor`. Below: the install script, updates, building from source, prerequisites and what each platform supports, so you end up with one working `tb` on your `PATH` and a plain report of what it can and cannot do there.

## What you need first

`tb` reads mail that Thunderbird or Betterbird has already downloaded. It never creates
accounts, so the one thing it cannot do without is an existing profile with mail in it. Every
other requirement depends on which features you want. `tb doctor` checks all of these on the
machine in front of you, so trust its report over this table.

| What you need | What it is for |
| --- | --- |
| An existing, populated Thunderbird or Betterbird profile | Everything. `tb` reads mail; it never creates accounts. |
| Linux on x86-64 or arm64, built with cgo, plus NSS (`libnss3`, `libnspr4`) | Direct send, credential storage, `authcheck` and `sentcheck` |
| A macOS or Windows build | Reading, searching and the cache only |
| A Thunderbird-family client on `PATH` (Betterbird recommended), or a Flatpak install | `--sync` only |
| A desktop session, a running mail client to join, or `Xvfb` | `--sync` on a machine with no screen |
| Linux or macOS | The `install.sh` quick install |
| Go 1.25 or newer | Building from source |

Reading and searching a profile that is already synced need no mail client running at all.

## Installing with the script

The install script downloads the latest release archive for your platform and puts the binary
in `~/.local/bin`. It works on Linux and macOS.

```bash
curl -fsSL https://raw.githubusercontent.com/avikalpa/thunderbird-cli/main/install.sh | sh
tb doctor
```

Set `TB_INSTALL_DIR` before running the script to install somewhere else.

On Linux, direct sending decrypts the passwords and tokens stored in your profile with Mozilla's
NSS libraries. If `tb doctor` reports that the NSS runtime is missing, install it from your
distribution. On Debian and Ubuntu that is usually:

```bash
sudo apt install libnss3 libnspr4
```

## Updating

`tb update` replaces the running binary with the latest release, and `--check` only reports
whether a newer one exists.

```bash
tb update
tb update --check
```

`tb update` does not work on Windows yet. Release archives are published for Windows, so
download a fresh one when you want to update there.

## Building from source

Build from source when you want to work on `tb`, or when you need a build for a platform the
release archives do not cover. Direct send needs a Linux build with cgo enabled and the NSS
libraries available.

```bash
git clone https://github.com/avikalpa/thunderbird-cli
cd thunderbird-cli
go build -o bin/tb ./...
./bin/tb doctor
```

## Keeping one binary on the machine

It is easy to end up with several copies of `tb`. `go build` leaves one in `./bin/tb`,
`install.sh` writes to `~/.local/bin` by default, and `tb update` replaces only the copy it is
running from. Interactive and non-interactive shells often have different `PATH`s, so
`ssh buildbox 'tb ...'` and your own terminal can end up running different builds without you
noticing.

Pick one canonical path and always install over it. `scripts/install-local.sh` builds the
working tree and installs it for you:

```bash
./scripts/install-local.sh                      # installs to /usr/local/bin/tb
TB_INSTALL_DIR=~/.local/bin ./scripts/install-local.sh
```

`/usr/local/bin` is the default because it is on the non-interactive `PATH`. `tb doctor` lists
every `tb` it can find and warns when they disagree.

## Checking what this machine can do

The same release can behave differently from one machine to the next, depending on the
platform, the libraries installed and whether a display is reachable. Three commands tell you
what the binary in front of you supports, so you never have to guess:

```bash
tb doctor
tb features
tb version
```

`tb doctor` inspects profile detection, the cache backend and runtime dependencies, and reports
which display `--sync` would use. `tb features` shows the cache backend and send capabilities
compiled into this build. `tb version` prints the build version.

## What each platform supports

Linux release builds are the best-supported path. Direct send there depends on the NSS runtime
libraries, and `tb doctor` tells you whether the current binary and machine can do it.

On macOS and Windows the focus is search, profile discovery, reading and cache operations.
Portable release builds may not include direct send yet. Use `tb features` and `tb doctor`
rather than assuming.

## Why the 3.x releases are easier to install

The 3.x release line is where `tb` stopped needing PostgreSQL before it could be used. The
changes were deliberate:

- SQLite is now the default cache backend.
- PostgreSQL is still supported, but only when you explicitly ask for it.
- `tb doctor`, `tb features` and `tb update` are first-class commands.
- Release archives and the installer script are part of the product.
- The binary reports its own capabilities, especially whether it can send directly using the
  secrets stored in your profile.

Together these make `tb` easier to install, easier to carry to another machine, and easier to
understand when a platform-specific limit blocks a feature.

## See also

- [Searching and reading mail](searching-and-reading.md) for your first searches
- [How tb stores and refreshes mail](storage-and-sync.md) for the cache and `--sync`
- [Troubleshooting](troubleshooting.md) for NSS and send problems
