# mautrix-zalo

Self-hosted Zalo bridge for a Beeper account. One foreground `mautrix-zalo` process dials hungryserv over the appservice websocket and, after PC QR login, Zalo's HTTPS API. Beeper does not dial this process, and there is no public address.

## Messaging and recovery

The Go connector uses Matrix bridgev2 and the Zalo PC session. Direct chats and groups have separate per-login rooms. It discovers friends and joined groups, then uses live traffic and phone history to find other threads. The Android tablet is optional for testing.

Set `ZALO_CHAT_STREAM=1` to pilot realtime chat queues. The stream and Sync V2 share a socket. The first successful HTTP snapshot records a baseline and queues timestamped messages that arrived since polling started. Later snapshots reconcile new messages, including across restarts. The configured `network.poll_interval_seconds` accepts 5–3600 with an effective minimum of 30 seconds. Snapshot-only operation can miss a burst.

Set `bridge.send_reconnect_wait: 30s` in the Beeper config to let outgoing events wait for the saved Zalo login during startup. The default `0s` can reject messages before they reach the outbox. The wait ends early when the login is ready. It does not replay failed events.

During stream recovery, the bridge saves incoming pages and HTTP snapshots before delivering the pending messages in timestamp order. It releases the queue after the final recovery page or allows fallback delivery after 15 seconds. A message recovered after newer events have reached Matrix can still appear late. Reimporting history preserves existing Matrix events and their timeline positions.

When only a client ID is available, the bridge also uses the sender to distinguish simultaneous messages in the same chat. Interrupted multi-page pulls retain the IDs needed for the next page. Incoming texts and self messages stay queued until the bridge records a Matrix mapping. The outbox records the original Matrix event and client ID. It retries confirmed pre-delivery network failures. If a send might have reached Zalo, check the conversation before resending. A matching text echo can settle the send. This requires an established login and an event delivered to the connector.

Outgoing attachments stay queued across restarts if a Matrix download or a Zalo upload fails temporarily. The worker checks every ten seconds and can restart an upload from the beginning. Immediately before publishing, it replaces the stored Matrix attachment keys with the actual media type. If the confirmation is lost, it waits for a self message with the same account, chat, client ID and media type plus a valid server message ID. Without that evidence the send remains unconfirmed. Check Zalo before manually resending. Older unconfirmed attachments are left alone.

| Content | Zalo to Beeper | Beeper to Zalo |
| --- | --- | --- |
| Text | Live and phone history | DM and group sends |
| Stickers | Animated GIF or WebP when available, then static image | Matching Zalo sticker, otherwise photo or file |
| Images | Image, with thumbnail fallback | HD photo for decodable images, otherwise file |
| Video | Matrix video where retrievable | Inline H.264 MP4 with AAC or no audio, otherwise the original file |
| Voice notes | Matrix voice note | AAC voice bubble for compatible recordings up to 1 MiB after conversion, otherwise the original file |
| Files and other audio | Matrix attachment where retrievable | Original file |

Media sends are experimental. The connector limits files to 100 MiB and only supports outgoing captions on photos. Unavailable downloads retain a notice with available metadata. Actual playback, animation and composer support depend on the clients.

## Import and check history

Signing in starts the full history sync. Approve it in Zalo on the phone and keep Zalo open until the bridge bot says the phone is finished. The import then runs by itself, continues after a restart, and ends with one message saying it is done. The commands below are only for repeating or repairing a sync.

To try a single chat first, start in one existing Zalo room. Keep the primary phone online and approve each Sync V2 request in Zalo.

- `!zalo sync-phone here` requests all available messages for that room after discovering the phone's conversation index.
- `!zalo sync-phone recover` in the bridge bot DM with one login requests all available history again. It reports skipped records by reason and queues only chats with newly stored messages. These can include recent activity. Deleted and recalled content stays excluded. Records without an ID, timestamp or verified sender cannot be restored unless the phone supplies the missing data.
- `!zalo sync-phone report` checks saved history against bridge mappings, samples up to 25 mapped attachments and counts pending deliveries. It makes no edits.
- `!zalo sync-phone` resumes from the last completed transfer, overlapping the boundary millisecond. If the phone goes quiet partway, the bridge asks again for the chats it missed, and a later sync requests only what is still incomplete. `!zalo sync-phone full` requests all available direct and group history again, including unchanged chats. Use `!zalo sync-phone cancel` to stop a transfer.
- Incoming live attachments and stickers stay queued across restarts if the bridge encounters a temporary download or Matrix upload error. Retries start after 15 seconds and back off to five minutes. Expired links and unsupported content still use the usual preview or notice. Playback failures on the receiving device happen after delivery and do not trigger a resend.
- Phone history imports retry interrupted attachments after 2 seconds and then 8 seconds, with up to 20 seconds of extra waiting per page. If retries run out, initial imports and forward catch-up keep a notice. Older queued pages stop before the affected attachment so the next request can resume there. If Zalo is reachable but that link keeps failing, the page continues with a notice after three requests, or on the first request when the message is over 30 days old. Expired links and links to retired Zalo hosts use a preview or notice straight away.
- Reply to an old placeholder with `!zalo repair-media` to check it. Repeat with `!zalo repair-media apply` to attempt one in-place edit after verifying the original. When the bridge cannot decrypt an old event or check its edits, it leaves the placeholder alone. This includes encrypted rooms with `ratchet_on_decrypt` enabled. A full phone transfer may supply a fresh link. Expired files can remain unavailable.

A transfer can only recover what Zalo returns. Keep backfill and its queue enabled with appropriate DM and group limits. Set `backfill.queue.manual: true` to let Beeper request older pages when scrolling. This uses already saved history. Existing rooms catch up in chronological pages of up to `backfill.max_catchup_messages` each. Test a DM and a group before using full import. Existing rooms are reused. Gaps between already bridged messages appear in the report. Automatic middle insertion is disabled while ordering and notifications remain unverified.

The binary is not started by bbctl.

`bbctl run` does not support this bridge. The error is: Unsupported bridge type for bbctl run. Do not use `bbctl run --custom-startup-command` to pretend otherwise. Do not add zalo to officialBridges. Do not modify bridge-manager. There is no `zalo` template. `--type bridgev2` is required.

Not affiliated with Beeper, Zalo, or VNG. An unofficial client can break or violate Zalo's terms; that risk stays with the operator. Beeper does not support self-hosted bridges in the normal support channel. The room is [#self-hosting:beeper.com](https://matrix.to/#/#self-hosting:beeper.com).

License: Apache-2.0 (`LICENSE`).

## Limitations

Planned work is in the [roadmap](ROADMAP.md).

- One Beeper user and one Zalo login. Relay is off. Permissions name that one user and nobody else.
- The Beeper chat-networks screen has no Zalo row. There are no spaces and no "start chat" entry. Setup is a DM to `@sh-zalobot:beeper.local`. Open a portal with the bot's `pm` command.
- `bridgeType` stored by `bbctl config` is `bridgev2`, not `zalo`. A missing Zalo icon is not a failed registration.
- Reactions work in both directions with Zalo's six default emoji (👍 ❤️ 😆 😮 😢 😠). Beeper refuses any other emoji. A person can add several different ones to a message. Zalo also counts repeated taps of the same emoji, which Beeper shows once. Receiving reactions needs `ZALO_CHAT_STREAM=1`, and reactions made before the feature was first enabled are not imported.
- Replies work in both directions. From Beeper only a text message can quote; an attachment sent as a reply arrives without the quote. If the bridge does not know the original's Zalo ID, the text is sent as an ordinary message. A reply whose original is not in Beeper shows the quoted text above it. Messages imported before this feature was added keep no link to what they replied to.
- Recalled messages (thu hồi) work in both directions. A message recalled in Zalo, or removed for everyone by a group admin, disappears from Beeper and from the saved phone history. Deleting your own message in Beeper recalls it in Zalo. Beeper hides the message before Zalo answers, so if Zalo refuses, for example because its time limit has passed, the bot posts a notice in the chat saying the message is still on Zalo. Someone else's message can't be recalled.
- Deleting is not recalling. A message that you delete only for yourself in Zalo is also removed from your Beeper, and the other person keeps it. If they delete a message only for themselves, nothing changes in your Beeper. In the other direction, the bridge has no "delete for me": deleting your own message in Beeper through the bridge always recalls it for everyone. Clearing a whole chat in Zalo does not clear it in Beeper.
- Mentions work in both directions in group text messages, including text replies. Someone mentioning you, or everyone (`@All`), in Zalo counts as a mention of you in Beeper. Imported history shows the links but never notifies. From Beeper, `@room` becomes Zalo's `@All` only when Beeper marks it as a mention of the room; typing the word has no effect. Zalo decides whether you may mention everyone. Beeper suggests the group's members once the bridge has added them (see below). As in Zalo, you can't mention yourself: that is sent as ordinary text. A mention that can't be matched to a Zalo user, and any mention in a direct chat or photo caption, is sent as ordinary text.
- Polls work in group chats, and need `ZALO_CHAT_STREAM=1`. A new Zalo poll appears in Beeper as a poll, and an older one appears when something next happens to it. Beeper asks the bridge for the results about once a minute while the poll is on screen, so a vote can take that long to show. You can vote, change your vote and withdraw it from Beeper, and create a poll there with one choice or any number of choices.
  - For an anonymous poll, Beeper shows only the totals. (A phone history import can still contain lines about who voted.) If a poll hides its results until you vote, Beeper does too, and Zalo doesn't let you change that vote.
  - Zalo allows 2 to 30 different options of up to 120 characters, and a question of up to 200. It has no polls in direct chats. The bridge refuses anything else with a reason.
  - A poll created in Beeper has Zalo's normal settings, except that members can't add options. You can add options, set a deadline or close a poll only in Zalo.
  - If Zalo doesn't confirm a vote or a new poll, Beeper reports an error and the bridge doesn't send it again. Check Zalo before you repeat it.
  - A poll that the bridge can't read is shown as text. Imported history also shows polls as text, and polls that are already in Beeper as text are not changed.
- When someone calls you on Zalo, the bridge posts a message in that chat, such as "Incoming voice call. Answer it in the Zalo app.", so that Beeper notifies you. This works for voice and video calls, and for calls in groups that are already bridged. It is an ordinary message without a call button, because Beeper's button can't open Zalo. The alert has worked with real direct and group calls. The call's receipt follows as its own line, for example "Missed voice call". Zalo sends no receipt for a group call, so the bridge writes one that reads the same but has no duration. Both appear as the caller if the bridge can match the caller to a person in Beeper. Otherwise the bridge bot posts them and names the caller. The bridge only watches: it never answers, declines or carries a call. It needs `ZALO_CHAT_STREAM=1`. Set `network.call_start_notices: false` to turn it off.
- Everyone in a group is added to Beeper in the background after the bridge connects, without a notice in the chat. The owner and admins come first. The first time takes a while: about 80 people a minute, so over 10 minutes for a group of 1,000. After that, people are added when they join and removed when they leave. A change that Zalo did not announce to the bridge is found within about 15 minutes. Beeper shows a line when one person joins; larger additions and all departures are silent. Messages from someone who left keep their name and picture.
- Nobody is removed on the word of a member list that is empty, incomplete or hidden by the group's admins. Leaders of a Zalo community can let ordinary members see only the leaders. Beeper then lists the leaders and the people who write, and someone who has left stays listed. People whose name Zalo does not give are left out until they write.
- Typing, call audio and video, and end-to-end encrypted Zalo chats remain unsupported.
- `encryption.require` stays true. The bridge must consume to-device events and device lists on the appservice transaction. Do not point this config at Synapse. hungryserv does not implement the full Matrix client-server API. `encryption.appservice: true` is not a Synapse setting.
- hungryserv allows one websocket per registration. A second connection, including `bbctl proxy`, gets close `4001` `conn_replaced` and one side dies. Do not run `bbctl proxy`.
- The homeserver URL is not stable. Read it from the file `bbctl config` wrote. Do not hardcode a host.
- No published container image. The Dockerfile does not build in a tree that has no `go.mod`. `./build.sh` exits with an error if `go.mod` is absent and does not fetch a module.
- No systemd integration inside bbctl. `contrib/mautrix-zalo.service` is an operator unit, not `bbctl run`.

## Register and configure

Flags go before the bridge name. `bbctl config sh-zalo --type bridgev2` fails with: Too many arguments specified (flags must come before arguments).

The bridge name must match `^[a-z0-9-]{1,32}$` and start with `sh-`. Use `sh-zalo`. `sh-Zalo` and `sh_zalo` fail the character rule. `zalo` fails the `sh-` rule. Do not pick a name that contains another network's identifier (`sh-zalotelegram` would be guessed as telegram).

Generate a long pickle key once, before the first `bbctl config`. Rotating it later makes stored Megolm sessions unreadable. The template default is the shared literal `bbctl`; do not leave that in place.

```
python3 -c 'import secrets; print(secrets.token_hex(32))'
bbctl login
bbctl config --type bridgev2 --param pickle_key=PASTE_A_LONG_RANDOM_SECRET --output config.yaml sh-zalo
python3 scripts/merge_network_config.py config.yaml
python3 scripts/check_beeper_config.py config.yaml
mkdir -p logs
chmod 0600 config.yaml
```

`bbctl config --type bridgev2` is the registration. It does all of the following:

1. Confirms the logged-in Beeper user.
2. PUTs the appservice as self-hosted with push disabled, so hungryserv expects the bridge to open the websocket. Do not pass `--address`. Push mode would publish a public URL, and this bridge does not use it.
3. POSTs bridge state `STARTING` with reason `SELF_HOST_REGISTERED`, `isSelfHosted` true, and `bridgeType` `bridgev2`.
4. Writes bridgev2 YAML. Mode is `0600`. The file has no `network:` section. That is expected. `scripts/merge_network_config.py` prepends `config/network.example.yaml` and sets `bridge.command_prefix` to `!zalo` when bbctl omitted it. The framework default for an omitted prefix is `!`, which collides with other bridges.

`bbctl config` does not print a startup command for type `bridgev2`. Start the binary yourself. It also does not create the data directory. `bbctl run` is not how you create it.

Run the process with its working directory set to the directory that should hold the database and the log file. A relative `-c` path is resolved from that directory too.

```
mautrix-zalo -c config.yaml
```

Do not run `mautrix-zalo -e`. That writes the bridge's own example, which is not a hungryserv config. Do not run `mautrix-zalo -g`. A locally generated registration is not the one hungryserv issued, and Beeper will not accept it.

`config/bbctl-bridgev2.example.yaml` is a redacted shape, not a config you can boot. The checker rejects it because every secret contains `PLACEHOLDER`.

### What you must not edit

Leave these as bbctl wrote them:

- `homeserver.address`, `homeserver.domain: beeper.local`, `homeserver.software: hungry`, `homeserver.websocket: true`, `homeserver.status_endpoint: null`, `homeserver.async_media: true`
- `appservice.id`, `appservice.as_token`, `appservice.hs_token`, `appservice.bot.username` (`sh-zalobot`), `appservice.username_template` (`sh-zalo_{{.}}`), `appservice.address: irrelevant`, `appservice.port: 4000`
- `double_puppet.servers.beeper.com` (the hungry URL) and `double_puppet.secrets.beeper.com` (`as_token:` plus the as_token). Never put `beeper.local` in the double-puppet server map. Ghosts and the bot live on `beeper.local`. The human user lives on `beeper.com`.
- `bridge.permissions`: exactly `@yourname:beeper.com: admin`. No `*`.
- `encryption.allow`, `encryption.default`, `encryption.require`, and `encryption.appservice` all true. `encryption.msc4190` false.
- `provisioning.shared_secret` and `public_media.signing_key` (both the asmux login token). `provisioning.prefix` stays `/_matrix/provision`.
- `database.type: sqlite3-fk-wal` and the `database.uri` bbctl wrote.
- `matrix.federate_rooms: false`, `public_media.enabled: false`, `direct_media.enabled: false`, `bridge.relay.enabled: false`, `bridge.split_portals: true`

`appservice.port` `4000` is not the connector `DefaultPort` `29342`. Do not "fix" 4000 back to 29342. Beeper dials neither port. Do not publish port 4000. The template binds `0.0.0.0` because that is what bbctl emits; binding localhost is optional and is not required.

`bbctl config` on an existing bridge PUTs again and can issue new tokens. If you regenerate, install the new file and restart. Do not keep a cached as_token from the first run. To inspect the current registration without another PUT:

```
bbctl register --get --json sh-zalo
```

That GET is not the setup command. `bbctl register sh-zalo` without `--get` still PUTs, and it posts state `RUNNING` with an empty bridge type. Do not use it to set this bridge up.

## Secrets

`config.yaml` holds every bridge credential in plaintext. Mode `0600`. Losing the file is equivalent to leaking all of them. Do not commit it. `.gitignore` ignores `config.yaml`, `registration.yaml`, `*.db`, and `*.log`. The merge script refuses to edit anything under `config/` so the shape example stays a shape example.

| Secret | Where it lives | What it is for |
| --- | --- | --- |
| Beeper access token (`syt_` or `bat_`) | `$HOME/.config/bbctl/config.json` | `bbctl` talking to Beeper. Not the bridge config. |
| `appservice.as_token` | `config.yaml` | Websocket `Authorization` bearer, double-puppet secret, bridge-state bearer. |
| `appservice.hs_token` | `config.yaml` | Homeserver-to-appservice bearer on in-process HTTP. Distinct from the as_token. |
| `provisioning.shared_secret` and `public_media.signing_key` | `config.yaml` | The asmux login token from whoami. Provisioning is not the v1 setup UI. |
| `encryption.pickle_key` | `config.yaml` | Encrypts crypto state in the sqlite file. Set once with `--param pickle_key=`. |
| Zalo session | bridge sqlite database, not YAML | Native PC QR login stores the resulting session metadata and cookie after phone confirmation. |

Do not paste `bbctl whoami --raw` into a ticket or a chat. The raw payload includes `asmuxData.login_token`. `bbctl whoami` without `--raw` is the status command.

Do not export `BEEPER_BRIDGE_REGISTRATION_FILE`. That variable is also the flag `bbctl proxy` reads, and this bridge does not use the proxy.

The bridge uses the native PC QR flow by default. In the management room, send `!zalo login`; the bot posts a QR image. Scan it with the Zalo mobile app and approve the login on the phone. The bridge then obtains `zpw_sek` itself and bootstraps the encrypted session metadata. Do not copy a browser cookie unless using the compatibility cookie flow explicitly.

The checker prints key names only. It does not print token values. It rejects `PLACEHOLDER`, `REPLACE_ME`, the pickle key `bbctl`, and any mode with group or other permission bits.

## Database and storage

Linux paths from the bbctl tree this packaging was written against (`bridge-manager` `v0.15.0-28-g730db75`). Older docs say `~/.config/bbctl.json` and `~/.local/share/bbctl`. The code migrates the config to `$HOME/.config/bbctl/config.json` and stores data in `$HOME/.local/share/bbctl/prod` (`{bridge_data_dir}` for `--env prod`, the default). Darwin uses a different data root. Do not trust `userInfo.hungryUrl`; it is decoded and ignored.

| Path | What it is |
| --- | --- |
| `$HOME/.config/bbctl/config.json` | bbctl credentials. Mode `0600`. |
| `$HOME/.local/share/bbctl/prod` | `bridge_data_dir` for prod. |
| `$HOME/.local/share/bbctl/prod/sh-zalo/` | Recommended working directory. `bbctl config` does not create it. You do. |
| `{cwd}/config.yaml` | The checked config. Mode `0600`. |
| `{cwd}/sh-zalo.db` | Default database. The URI is `file:sh-zalo.db?_txlock=immediate`, relative to the process cwd, type `sqlite3-fk-wal`. |
| `{cwd}/sh-zalo.db-wal`, `{cwd}/sh-zalo.db-shm` | SQLite WAL files beside the database. |
| `{cwd}/logs/bridge.log` | JSON log. The config path is `./logs/bridge.log`. Create `logs/` before the first start or the file writer fails on open. |
| `{database_dir}/sh-zalo-sh-zalo.db` | Only if `database_dir` is set in the bbctl config. The doubled prefix is what the template emits (`{database_dir}/sh-zalo-` plus the bridge name). Open the URI in the config. Do not invent a path. |
| `/data/config.yaml`, `/data/sh-zalo.db`, `/data/logs/bridge.log` | Same layout inside the container. `/data` is the working directory. |

`max_open_conns` is 5 and `max_idle_conns` is 2. bbctl does not generate a Postgres URI. Keep sqlite.

Zalo session state belongs in that sqlite file (login metadata), not in a second secret file the delete path cannot see.

### Delete and reset

```
bbctl delete sh-zalo
```

That removes the bridge on Beeper's servers (rooms and ghosts) after a confirmation prompt. Local files are removed only when they live in `{bridge_data_dir}/sh-zalo`, which is `$HOME/.local/share/bbctl/prod/sh-zalo` if you used the recommended directory. `bbctl delete` does not remove a database that exists only because `database_dir` is set, and it does not remove `/var/lib/mautrix-zalo` or any other cwd. Deleting the bridge from the Beeper client does not delete the local database either.

Re-registering against a leftover sqlite file fails with room-membership errors: the bridge still believes it is in rooms Beeper has dropped. After a delete, remove `sh-zalo.db`, the `-wal` and `-shm` files, and the old config before you run `bbctl config` again.

## Health and status

There is no HTTP health URL. Beeper never connects to port 4000. Status moves on the appservice websocket as `bridge_status` (`state_event` in screaming snake case). `bbctl whoami` is how you read it back. The whoami object uses camelCase (`stateEvent`, `isSelfHosted`, `bridgeType`) and is a different schema from the websocket event.

Immediately after `bbctl config`, `bbctl whoami` shows `sh-zalo` self-hosted, `bridgeType` `bridgev2`, state `STARTING`. The process has to move that forward itself. If it stays on `STARTING`, the bridge never sent `bridge_status`.

| `state_event` | When |
| --- | --- |
| `STARTING` | `bbctl config` just registered the bridge (`SELF_HOST_REGISTERED`). Also a process that is still coming up. |
| `UNCONFIGURED` | Process is connected and there is no Zalo login yet. This is the healthy idle state. |
| `CONNECTING` | A login is in progress. |
| `CONNECTED` | The live session bootstrapped successfully and the bridge is serving the account. |
| `BACKFILLING` | Reserved for history catch-up; current startup establishes chat state without a full historical backfill. |
| `TRANSIENT_DISCONNECT` | A temporary Zalo or hungryserv connection failure. |
| `BAD_CREDENTIALS` | Zalo rejected the stored `zpw_sek` cookie or the login metadata is invalid. |
| `UNKNOWN_ERROR` | The session client returned an unexpected error. Not proof that Zalo rejected anything. |
| `LOGGED_OUT` | The Matrix user logged the network out. |
| `RUNNING` | What a bare `bbctl register` posts. Not the steady state for this bridge. |
| `BRIDGE_UNREACHABLE` | Beeper cannot see the bridge process. |

`DELETED` is not a state this bridge sends.

One websocket to hungryserv. Do not also run `bbctl proxy` "to check the connection". The proxy would announce `UNCONFIGURED` and then lose the socket to `conn_replaced`, and it cannot clear that state for you.

Logs: stdout at debug, pretty-colored, plus `./logs/bridge.log` as JSON (100 MB, 10 backups, no compression). Do not log the config. A Matrix websocket line means the process reached hungryserv; a Zalo session login is confirmed separately by the connector state and its session errors.

Provisioning debug routes are enabled because the bbctl template turns them on. They are on port 4000, which you do not publish. The v1 setup UI is the bot DM, not the provisioning API and not the Beeper chat-networks dialog.

The management room is `@sh-zalobot:beeper.local`. Ghosts are `@sh-zalo_<remote id>:beeper.local`. The remote id has to be one Matrix-localpart-safe token; the connector encodes it before the username template. Your own messages should appear as `@you:beeper.com` (double puppet), not as the bot.

## Run it

Foreground, from the data directory, after `mkdir -p logs`:

```
mautrix-zalo -c config.yaml
```

Stop it with SIGTERM. Do not copy bbctl's habit of exiting 1 after a requested shutdown.

A systemd unit is in `contrib/mautrix-zalo.service`. It is not supervised by bbctl. Create the user and the directory yourself, put the checked `config.yaml` there (mode `0600`), and point `ExecStart` at the binary you built. `bbctl delete` will not remove `/var/lib/mautrix-zalo`. The unit's `ExecStartPre` creates `logs/`.

### Docker

Build only after `go.mod` and `cmd/mautrix-zalo` exist in the tree. No image is published.

```
docker build -t mautrix-zalo .
```

`Dockerfile.ci` is the runtime stage for a binary you already built with `./build.sh`. Both runtime images include FFmpeg. For native video and voice sends outside Docker, install ffmpeg and ffprobe with the fd protocol available. If preview generation or voice conversion fails, the bridge sends the original file. A lost send acknowledgment never triggers a second publication. The bridge converts horizontal Zalo PNG sticker strips into looping GIFs in Go, using the catalog frame duration. It keeps native GIF and animated WebP files intact. If animation is unavailable or the strip dimensions are invalid, it tries a static sticker.

Mount the checked config at `/data/config.yaml`. The entrypoint `docker-run.sh` refuses to start when that file is missing, when `network:` was not merged, or when the file still contains `PLACEHOLDER`. It does not call bbctl, does not run `mautrix-zalo -e` or `mautrix-zalo -g`, and ignores a `registration.yaml` if one is lying next to the config. It creates `/data/logs`, then execs `mautrix-zalo -c /data/config.yaml` as uid 1337.

```
docker run --rm -v $HOME/.local/share/bbctl/prod/sh-zalo:/data mautrix-zalo
```

The host directory must already contain the checked `config.yaml`. The container does not register the bridge.

## Development

Packaging checks do not need Go, a Beeper account, or a Zalo account:

```
python3 -m unittest discover -s packaging -v
```

`make check` runs that. Details, the Go build, and what not to commit are in `docs/development.md`.
