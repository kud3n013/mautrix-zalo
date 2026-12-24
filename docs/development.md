# Development

This guide is for people who build, test or change the bridge. Setup and use are in the [README](../README.md). How the parts work together is in [architecture](architecture.md), and Zalo's side is in the [protocol notes](zalo-protocol.md).

- [Requirements](#requirements)
- [Build](#build)
- [Checks](#checks)
- [Rules for the code](#rules-for-the-code)
- [Checks with a real account](#checks-with-a-real-account)
- [Containers](#containers)
- [What not to commit](#what-not-to-commit)

## Requirements

- Go 1.27 or newer. Go 1.26 also works, but only with `GOEXPERIMENT=jsonv2` in the environment, because mautrix-go imports `encoding/json/v2`. The checks on GitHub use both versions.
- A C compiler, because the bridge uses `mattn/go-sqlite3`. `CGO_ENABLED=0` cannot build the program.
- Python 3 for the packaging checks. They use only the standard library.
- Optional: `ffmpeg` and `ffprobe`, to send native videos and voice notes.

The module is `go.mau.fi/mautrix-zalo`. `go.mod` sets the version of mautrix-go. Do not change it to the older version that `bbctl` uses.

## Build

```bash
./build.sh
```

This runs `BINARY_NAME=mautrix-zalo go tool maubuild` and writes the program `mautrix-zalo` to the repository folder. It adds the commit and the build time to the program. If `go.mod` is missing, the script stops with exit code 1 and does not download anything.

For a quick build without this information:

```bash
go build -o mautrix-zalo ./cmd/mautrix-zalo
```

To see what a program was built from:

```bash
go version -m ./mautrix-zalo
```

## Checks

Run these before a commit. None of them needs a Beeper or Zalo account, and they can run at the same time.

Format the code:

```bash
gofmt -w .
```

Look for common mistakes:

```bash
go vet ./...
```

Run the Go tests:

```bash
go test ./...
```

Run them again with the race detector. This takes longer:

```bash
go test -race ./...
```

Run the packaging checks:

```bash
python3 -m unittest discover -s packaging -v
```

`make check` runs the same packaging checks. It does not run the Go tests.

Look for whitespace errors:

```bash
git diff --check
```

GitHub also runs `gofmt -l .` (it must print nothing), the build, `python3 -m compileall packaging scripts`, and `sh -n build.sh docker-run.sh`.

### What the packaging checks do

- They read both files in `config/`, merge them in a temporary file, and check the result with `scripts/check_beeper_config.py`.
- They check the syntax of `build.sh` and `docker-run.sh`, and that `build.sh` stops without a `go.mod`.
- They check that the README and this guide still contain certain commands and warnings.
- They run the [reliability checker](reliability-test.md) and the check of repeated requests on invented databases and servers.
- They do not build the bridge and do not contact Beeper or Zalo.

### What the Go tests cover

The tests work offline. They cover repeated texts, equal timestamps, pages that are saved only in part, reconnects, lost confirmations, encrypted Matrix media and edits of old messages.

`pkg/connector/probe_live_test.go` is different. It uses a real session from a bridge database, and is skipped unless `ZALO_PROBE_DB` is set.

Failures between Beeper, the bridge and Zalo are in `reliability_test.go`, `order_test.go`, `steady_test.go` and `unconfirmed_test.go`. `steady_test.go` uses the framework's real Matrix client with a local server that follows the specification. It does not show what Beeper's server does. [Two live checks](reliability-test.md#what-the-offline-tests-show) cover that.

## Rules for the code

- Only `pkg/netpolicy` may import `net/http`. Its default policy connects to nothing.
- `pkg/zalolib` and the safeguard packages use only Go's standard library. `internal/modcheck` checks both rules.
- Keep test accounts and recorded messages out of the test data.
- After a change to the database, run the setup of the tables twice on a private copy, and compare the number of logins, rooms and messages.
- Do not modify bridge-manager, and do not add zalo to `officialBridges`.
- Do not feed the output of `mautrix-zalo -e` or `mautrix-zalo -g` to Beeper. The registration comes from `bbctl config --type bridgev2`. `bbctl run` does not support this bridge.
- Do not run `bbctl proxy`, and do not pass `--address`.

## Checks with a real account

Offline tests can't show what Zalo really does. A feature counts as done only when it has been confirmed in both apps. The [roadmap](../ROADMAP.md) lists what is left.

Only use an account and chats where you have permission to test. A second Android device helps, but is not required. Set up the bridge as in the [README](../README.md#set-up). Its data folder is outside the repository, so a live config can't be committed by accident.

1. Make sure that no other copy is running and that no sign-in is in progress.
2. Stop the old copy, wait until it has ended, and start the new one with `ZALO_CHAT_STREAM=1`.
3. Compare the commit in the log with the one you built, and look for `CONNECTED`.
4. Check with `bbctl whoami` that the state has left `STARTING`. Do not share the output of `bbctl whoami --raw`.
5. Wait for one snapshot, at least 30 seconds. Look in the log for reconnect loops and failed Matrix requests, and use `!zalo sync-phone report` to look for messages that are still waiting.
6. Send numbered messages in one direct chat and one group. Compare both apps, including messages from your own phone and messages sent while the bridge was stopped.
7. Look at attachments in the app of the person who receives them before you say that a format works.
8. Use `sync-phone here` and `sync-phone report` before you import more.

To measure lost and duplicate messages across a disconnect and a restart, follow the [reliability test](reliability-test.md).

To turn off the realtime connection, restart without `ZALO_CHAT_STREAM`. Saved work stays.

## Containers

No image is published.

| File | Use |
| --- | --- |
| `Dockerfile` | Builds the bridge with `./build.sh` and creates the image. The Dockerfile does not build in a tree that has no `go.mod` |
| `Dockerfile.ci` | Copies a program that was already built. It does not compile |
| `docker-run.sh` | The start script in both images |

```bash
docker build -t mautrix-zalo .
```

`Dockerfile.ci` uses Alpine Linux. A program built on a system with glibc, such as Debian, Fedora or Arch, is not expected to start there. Build it on Alpine first.

`docker-run.sh` does not register a bridge and does not call `bbctl`. It stops if `/data/config.yaml` is missing or not prepared, and ignores a `registration.yaml`. It creates `/data/logs` and starts the bridge as user ID 1337. For tests outside a container, `MAUTRIX_ZALO_DATA_DIR` and `MAUTRIX_ZALO_BINARY` change the data folder and the program.

Both images contain FFmpeg for native videos and voice notes. They also contain `olm`, but the program does not need it: mautrix-go uses its own Go version unless it is built with the tag `libolm`.

## What not to commit

- `config.yaml`, `registration.yaml`, databases, logs and the program `mautrix-zalo`. `.gitignore` covers these names.
- Zalo cookies, including `zpw_sek`. The session belongs in the bridge's database.
- A pickle key. Create it on the command line, and never put a default into the repository.
- The output of `bbctl whoami --raw` or `bbctl register`. Both contain tokens.
- Account and chat IDs, real names and message text.

`config/bbctl-bridgev2.example.yaml` is safe to commit. Every secret in it is a `PLACEHOLDER`, and the checker rejects the file. `scripts/merge_network_config.py` refuses to change anything in `config/`.
