# Development workflow

Operator setup, registration, secrets, storage, and health are in the README. This file is how to build and check the tree. Do not modify bridge-manager. Do not add zalo to officialBridges. `bbctl run` does not support this bridge.

## Checks

Packaging checks do not need a Beeper account or a Zalo account:

```
python3 -m unittest discover -s packaging -v
```

`make check` is the same command. The tests parse `config/network.example.yaml` and `config/bbctl-bridgev2.example.yaml`, merge them in a temp file, and run `scripts/check_beeper_config.py`. They syntax-check `build.sh` and `docker-run.sh`, and they run the no-`go.mod` guard by copying `build.sh` to an empty directory. They do not talk to Beeper or Zalo and they do not compile the bridge.

The module is `go.mau.fi/mautrix-zalo`, Go 1.26, the same mautrix revision as the other bridgev2 clones in this workspace. Do not pin it to bbctl's older mautrix. `cmd/mautrix-zalo` links `mattn/go-sqlite3`, so the build needs CGO and a C compiler. `CGO_ENABLED=0` cannot build the binary. `pkg/zalolib` and the safeguard packages stay on the standard library; only `pkg/netpolicy` may import `net/http`, and its default policy dials nothing.

```
gofmt -w .
gofmt -l .
go test ./...
go test -race ./...
go vet ./...
make check
go build -o mautrix-zalo ./cmd/mautrix-zalo
./build.sh
git diff --check
go version -m ./mautrix-zalo
```

## Delivery checks

The offline tests exercise repeated texts, matching timestamps, partial page rollback, reconnects, dropped confirmations, encrypted Matrix media and history edits. Keep test accounts and captured messages out of fixtures. On a private SQLite backup, verify schema initialization twice and compare login, room and message counts.

For an authorized live pilot, enable `ZALO_CHAT_STREAM=1` on one process. Compare the running binary revision, CONNECTED log and registration. Check for reconnect loops, failed Matrix requests and queued work after a snapshot interval. In a designated DM and group compare numbered messages in both clients, including own-device echoes and recovery. Check attachments in the recipient client before claiming native support. Use `sync-phone here` and `sync-phone report` before widening the import. Disabling the environment flag on restart leaves saved work intact.


`./build.sh` is `BINARY_NAME=mautrix-zalo go tool maubuild`. If `go.mod` is missing it exits 1 and prints that command. It does not download a module and it does not call bbctl. The same command is the builder stage of the Dockerfile. The Dockerfile does not build in a tree that has no `go.mod`.

`Dockerfile.ci` copies a binary that `go build` or `./build.sh` already produced. It does not compile.

Do not run `mautrix-zalo -e` or `mautrix-zalo -g` and feed the result to Beeper. Registration is `bbctl config --type bridgev2`, described in the README. Do not pass `--address`. Do not run `bbctl proxy`.

## Run against a real Beeper account

Use a directory outside the git checkout so a live config cannot be committed:

```
mkdir -p $HOME/.local/share/bbctl/prod/sh-zalo/logs
```

Write `config.yaml` there with `bbctl config --type bridgev2 --param pickle_key=... --output`, then:

```
python3 scripts/merge_network_config.py $HOME/.local/share/bbctl/prod/sh-zalo/config.yaml
python3 scripts/check_beeper_config.py $HOME/.local/share/bbctl/prod/sh-zalo/config.yaml
```

Start `mautrix-zalo -c config.yaml` with that directory as the cwd. Relative paths `file:sh-zalo.db?_txlock=immediate` and `./logs/bridge.log` resolve against the cwd, not against the directory that contains the binary.

Confirm with `bbctl whoami` that state leaves `STARTING`. Do not paste `bbctl whoami --raw`.

## What not to commit

- `config.yaml`, `registration.yaml`, anything matching `*.db`, `*.log`, or the `mautrix-zalo` binary. `.gitignore` covers those names.
- Zalo cookies, including `zpw_sek`. Session state belongs in the bridge database.
- A pickle key. Pass it on the bbctl command line. Do not bake a default into the repo.
- Output of `bbctl whoami --raw` (it contains the asmux login token).
- Changes under `bridge-manager`, including a new template or an `officialBridges` entry.

`config/bbctl-bridgev2.example.yaml` is safe to commit because every secret is a `PLACEHOLDER` marker and the checker rejects the file. `scripts/merge_network_config.py` refuses to edit that directory.

## Container

No image is published. After the module builds:

```
docker build -t mautrix-zalo .
```

`docker-run.sh` is the entrypoint. It will not register a bridge. Mount a checked config at `/data/config.yaml`. The process uid in the image is 1337.

ffmpeg is omitted on purpose. This packaging does not convert stickers. `olm` stays in the image because the mautrix crypto stack links it.
