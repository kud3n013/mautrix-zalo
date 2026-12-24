# Configuration

This guide is for the person who runs the bridge. It explains the options, the registration with Beeper, and the states that the bridge reports. For a first setup, follow the [README](../README.md#set-up).

- [Options you can change](#options-you-can-change)
- [History import options](#history-import-options)
- [Values to leave alone](#values-to-leave-alone)
- [Registration](#registration)
- [What the bridge does to the config](#what-the-bridge-does-to-the-config)
- [Files and folders](#files-and-folders)
- [Bridge states](#bridge-states)
- [Names in Beeper](#names-in-beeper)

## Options you can change

Stop the bridge, change `config.yaml`, and start it again.

| Option | Default | Meaning |
| --- | --- | --- |
| `network.displayname_template` | `'{{or .DisplayName .UserID}} (Zalo)'` | The name of Zalo people in Beeper. `.DisplayName` can be empty. The checker wants the template to contain `UserID` and `Zalo` |
| `network.poll_interval_seconds` | `30` | How often the bridge asks for recent messages, from 5 to 3600. Values below 30 work as 30. The merge script writes `5`, so the real interval is 30 seconds |
| `network.phone_sync_on_login` | `true` | Ask the phone for its history after each new sign-in |
| `network.call_start_notices` | `true` | Write a message when someone calls. Needs the realtime connection |
| `network.send_read_receipts` | `false` | Tell Zalo what you read in Beeper. **Other people can then see that you read their messages.** It covers only messages that arrive while it is on. The [`seen` command](../README.md#hide-seen-and-typing) can change it for one chat or for all, without a restart. After `seen off all` or `seen on all`, this option no longer decides |
| `network.send_typing` | `false` | Tell Zalo while you type in Beeper. **Other people can see it.** `seen off` hides it in one chat, and `seen off all` in all chats. Typing from Zalo is always shown in Beeper, with the realtime connection |
| `bridge.send_reconnect_wait` | `0s` | How long a message from Beeper waits for the Zalo session while the bridge starts. With `0s`, such a message can be rejected before the bridge saves it. `30s` is a good value. The wait ends early when the session is ready. It does not send messages again that already failed |

The merge script adds only the first two options. The others appear in `config.yaml` after the first start. The two that are `true` are also on when they are missing.

One setting is an environment variable, not a config option:

| Variable | Default | Meaning |
| --- | --- | --- |
| `ZALO_CHAT_STREAM` | off | `1` turns on the realtime connection. Any other value leaves it off. You can turn it off again at a restart without losing saved work |

These features need `ZALO_CHAT_STREAM=1`: incoming reactions, call alerts, and signals about people who join or leave a group.

## History import options

`bbctl` writes these values. With them, the bridge imports all saved history by itself.

| Option | Value from `bbctl` | Meaning |
| --- | --- | --- |
| `backfill.enabled` | `true` | Turns the import on |
| `backfill.max_initial_messages` | `50` | Messages loaded when a chat is created |
| `backfill.max_catchup_messages` | `500` | Size of one page when an existing chat catches up |
| `backfill.queue.enabled` | `true` | Loads older messages in the background |
| `backfill.queue.batch_size` | `50` | Messages in one background page |
| `backfill.queue.batch_delay` | `20` | Seconds between background pages |
| `backfill.queue.max_batches` | `0` | Limit of pages for each chat. The next option replaces it |
| `backfill.queue.max_batches_override` | `dm: -1`, `group_dm: -1` | `-1` means no limit. Direct chats use `dm`. Groups use `group`, and `group_dm` if there is no `group` |

To load older messages only when you scroll up in Beeper, set `backfill.queue.enabled: false` and `backfill.queue.manual: true`. This uses history that is already saved. `manual` appears in the config after the first start. This setup has not been tested here.

Test one direct chat and one group with `!zalo sync-phone here` before you import everything.

## Values to leave alone

`bbctl` writes these values, and Beeper or the bridge depends on them.

| Section | Values |
| --- | --- |
| `homeserver` | `address`, `domain: beeper.local`, `software: hungry`, `websocket: true`, `status_endpoint: null`, `async_media: true` |
| `appservice` | `id`, `as_token`, `hs_token`, `bot.username` (`sh-zalobot`), `username_template` (`sh-zalo_{{.}}`), `address: irrelevant`, `port: 4000`, `ephemeral_events: true`, `async_transactions: false` |
| `bridge` | `permissions` (only `@yourname:beeper.com: admin`, no `*`), `relay.enabled: false`, `split_portals: true`, `personal_filtering_spaces: true` |
| `database` | `type: sqlite3-fk-wal` and `uri`. `bbctl` does not write a Postgres address. Keep SQLite. The connection limits are `max_open_conns: 5` and `max_idle_conns: 2` |
| `double_puppet` | `servers.beeper.com` (the same address as `homeserver.address`), `secrets.beeper.com` (`as_token:` and then the `as_token`), `allow_discovery: false` |
| `encryption` | `allow`, `default`, `require` and `appservice` are `true`, `msc4190` is `false`, and `pickle_key` never changes |
| `provisioning`, `public_media` | `provisioning.shared_secret` and `public_media.signing_key` hold the same asmux login token. `public_media.enabled: false` |
| `matrix`, `direct_media` | `matrix.federate_rooms: false`, `direct_media.enabled: false` |

Why some of these look wrong but are not:

- **`port: 4000`.** The connector's own default is `29342`. Do not change 4000 to 29342. Beeper connects to neither. Do not publish the port. The template listens on `0.0.0.0`. You may use localhost instead.
- **`homeserver.address`.** This address can change. Take it from the file that `bbctl config` wrote. `bbctl` ignores the `userInfo.hungryUrl` value in the account data, so do not use that either.
- **`double_puppet`.** You are a user on `beeper.com`. The bot and the Zalo people are on `beeper.local`. Never put `beeper.local` in this list.
- **`encryption.appservice: true`.** This is for hungryserv, Beeper's server, and is not a Synapse setting. The bridge gets encryption messages and device lists over its websocket. hungryserv does not have the full Matrix client API, and Synapse can't replace it here.
- **`provisioning`.** The `bbctl` template turns on debug routes for this API. They are on port 4000, which you do not publish. You sign in through the bot, not through this API.

`scripts/check_beeper_config.py` checks most of these values before the first start. It prints key names, never secrets. It also refuses the words `PLACEHOLDER` and `REPLACE_ME`, the pickle key `bbctl`, and a file that others can read.

`config/bbctl-bridgev2.example.yaml` shows what the file looks like. You can't use it to start the bridge, and the checker rejects it.

## Registration

The facts about `bbctl` here come from its source code at version `v0.15.0-28-g730db75`.

`bbctl config --type bridgev2 ... sh-zalo` is the registration. It does this:

1. It checks which Beeper user is signed in.
2. It registers the bridge as self-hosted, without push. Beeper then waits for the bridge to open the websocket. Do not pass `--address`: it asks Beeper to push to a public address, and this bridge does not use one.
3. It reports the state `STARTING` with the reason `SELF_HOST_REGISTERED`, and the type `bridgev2`.
4. It writes the config with mode `0600`.

It has no `network:` section, because `bbctl` does not know Zalo. `scripts/merge_network_config.py` adds the section from `config/network.example.yaml`. If `bridge.command_prefix` is missing, the script also sets it to `!zalo`. Otherwise the prefix would be `!`, which other bridges use too. Running the script twice changes nothing more.

`bbctl config` does not print a start command for this type and does not create the data folder.

### The name

The name must have 1 to 32 characters from `a-z`, `0-9` and `-`, and start with `sh-`. `sh-Zalo`, `sh_zalo` and `zalo` are not valid. Do not put the name of another network in it: `sh-zalotelegram` could be taken for a Telegram bridge. This guide always uses `sh-zalo`.

### Commands that do not work here

| Command | Why not |
| --- | --- |
| `bbctl run` | It does not support this bridge. Do not use `--custom-startup-command` to get around that |
| `bbctl proxy` | It would take the one websocket that the bridge needs. Do not use it to test the connection either. Do not export `BEEPER_BRIDGE_REGISTRATION_FILE` either, because the proxy reads it |
| `bbctl register sh-zalo` | Not a setup command. It registers again and reports `RUNNING` with an empty type |
| `mautrix-zalo -e` | Do not use it. It writes a general example, not a config for Beeper |
| `mautrix-zalo -g` | Do not use it. It creates its own registration, which Beeper does not accept, and it replaces the tokens in `config.yaml` |

### Look at the registration

```bash
bbctl register --get --json sh-zalo
```

This does not register anything, but it has two side effects to know about:

- The output contains the bridge's tokens. Don't share it.
- It reports the state `RUNNING` with an empty type to Beeper, until the bridge reports its own state again.

If it answers `M_NOT_FOUND`, the registration does not exist anymore. `bbctl whoami` alone can't tell you this, because it can also leave out a bridge that is not connected.

### What the tokens are for

| Value | Used for |
| --- | --- |
| `appservice.as_token` | The bridge proves who it is to Beeper: on the websocket, in state reports, and when it sends your own messages under your name |
| `appservice.hs_token` | Beeper proves who it is to the bridge. It is different from the `as_token` |
| `provisioning.shared_secret`, `public_media.signing_key` | The asmux login token of your account |
| `encryption.pickle_key` | Protects the encryption keys in the database |

### New tokens

Running `bbctl config` again can create new tokens. Then replace the old config with the new one, prepare it again with the merge script and the checker, and restart. Use the same `pickle_key` as before, or the bridge can't read the encryption keys in its database.

## What the bridge does to the config

When the bridge starts, it writes `config.yaml` again. It adds options that are missing and removes options that it does not know. The folder and the file must therefore be writable. To prevent this, add `--no-update` to the start command.

One removed option is `provisioning.prefix`. The checker still asks for it, so after the first start it reports `provisioning.prefix must stay /_matrix/provision`. This does not affect the bridge.

## Files and folders

| Path | What it is |
| --- | --- |
| `$HOME/.config/bbctl/config.json` | Your Beeper sign-in for `bbctl`, mode `0600`. Older versions used `~/.config/bbctl.json`, and `bbctl` moves that file |
| `$HOME/.local/share/bbctl/prod/` | `bbctl`'s data folder for the normal Beeper service |
| `$HOME/.local/share/bbctl/prod/sh-zalo/` | The data folder in this guide. You create it |
| `config.yaml` | The config, mode `0600` |
| `sh-zalo.db`, `sh-zalo.db-wal`, `sh-zalo.db-shm` | The database |
| `logs/bridge.log` | The log, in JSON. A new file starts at 100 MB, and 10 old ones are kept, not compressed. The bridge also prints it to the terminal |
| `/data/` | The data folder in the container |

The database and the log use relative paths. They belong to the folder where you start the bridge, not to the folder of the program or the config.

If `database_dir` is set in `bbctl`'s config, the database is `{database_dir}/sh-zalo-sh-zalo.db`. The doubled name is correct. `database.uri` in `config.yaml` always has the real path.

On macOS, `bbctl` uses another data folder. This guide was not tested there.

### What `bbctl delete` removes

`bbctl delete sh-zalo` removes the bridge, its chats and its Zalo people from Beeper. It then deletes the whole folder `$HOME/.local/share/bbctl/prod/sh-zalo`, with everything in it.

It does not remove a database in `database_dir`, the folder `/var/lib/mautrix-zalo`, or any other folder. Delete those files yourself before you register again. With an old database, the bridge believes that it is still in chats that Beeper has removed, and fails with errors about room membership.

## Bridge states

The bridge reports its state to Beeper over the websocket. `bbctl whoami` shows it. The bridge has a general state, and each Zalo login has its own, shown after `remote:`. When all is well, you see `RUNNING` for the bridge and `CONNECTED` for the login.

| State | When |
| --- | --- |
| `STARTING` | `bbctl config` has just registered the bridge |
| `UNCONFIGURED` | The bridge is connected and has no Zalo login |
| `CONNECTING` | The bridge is opening the saved Zalo session |
| `CONNECTED` | The bridge opened the session and read the chat list |
| `BAD_CREDENTIALS` | The saved session is missing, incomplete, or belongs to another account |
| `UNKNOWN_ERROR` | Any other error while connecting, such as a network error or a session that Zalo refuses. It does not tell you which |
| `LOGGED_OUT` | You signed out in Beeper |
| `RUNNING` | The general state of a bridge that works. A bare `bbctl register` reports it too |
| `BRIDGE_UNREACHABLE` | Beeper can't reach the bridge |

What this means in practice:

- The connector does not send `TRANSIENT_DISCONNECT`, `BACKFILLING` or `DELETED`. If Zalo stops answering after `CONNECTED`, only the log shows it.
- After `UNKNOWN_ERROR`, the bridge does not connect again by itself, because `bbctl` writes `bridge.unknown_error_auto_reconnect: null`. Restart it, or set a time of at least one minute, such as `5m`.
- `bbctl whoami --raw` uses other names, such as `stateEvent`, `isSelfHosted` and `bridgeType`. Don't share its output: it has a login token.

## Names in Beeper

| Who | Address |
| --- | --- |
| The bot | `@sh-zalobot:beeper.local` |
| Zalo people | `@sh-zalo_<encoded ID>:beeper.local` |
| You | `@yourname:beeper.com`. Your own Zalo messages appear under this name, not as the bot |

The bridge type at Beeper is `bridgev2`, not `zalo`. A missing Zalo icon is not a failed registration.
