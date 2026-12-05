# Building and testing tb

This page is for people changing `tb` itself. It covers building from a checkout, running the
test suite, and installing your build so that every shell uses it. After reading it you can make
a change and check it on your own machine.

## Building a checkout

`tb` is a Go program. You need Go 1.25 or newer. Direct send and credential storage also need a
Linux build with cgo enabled and the NSS development and runtime libraries available; without
them the binary still builds, but `tb features` will report that direct send is unavailable.

```bash
go build -o bin/tb ./...
./bin/tb doctor
```

## Running the tests

The smoke suite runs `go test ./...`, builds `bin/tb`, and checks that `tb help` runs. If it
finds a Thunderbird or Betterbird profile, it also lists a profile, samples folders and runs a
small search, and it skips those steps when there is no profile.

```bash
./tests/run.sh
```

[tests/README.md](../tests/README.md) describes the environment variables it honours.

## Testing behaviour that depends on the machine

Some features depend on the machine more than on the code, especially direct send and how the
NSS runtime libraries are found. A release archive cannot tell you how those behave on a given
machine, so test them with a local source build on that machine.

## Installing your build

`scripts/install-local.sh` builds the working tree and installs it to one canonical path,
`/usr/local/bin/tb` by default, so interactive and non-interactive shells run the same build.
Set `TB_INSTALL_DIR` to install elsewhere.

```bash
./scripts/install-local.sh
TB_INSTALL_DIR=~/.local/bin ./scripts/install-local.sh
```

## See also

- [Installing](installing.md#keeping-one-binary-on-the-machine) for why one binary matters
- [CHANGELOG.md](../CHANGELOG.md) for what changed in each release
