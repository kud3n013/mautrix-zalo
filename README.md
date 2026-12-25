# mautrix-zalo

mautrix-zalo connects your Zalo account to [Beeper](https://www.beeper.com). Your Zalo chats appear in Beeper, and what you write there is sent through Zalo.

You run the bridge yourself, on your own computer or server. It signs in to Zalo as a PC client, with a QR code that you scan with your phone.

**Who it is for:** one person with one Beeper account and one Zalo account, who can use a terminal.

**Status:**

- Messages are bridged in both directions, in direct chats and groups. Several features still need a check with real chats, and sending media is experimental.
- The project is unofficial. It is not affiliated with Beeper, Zalo, or VNG. An unofficial client can stop working or break Zalo's terms. You carry that risk.
- Beeper's normal support does not cover self-hosted bridges. Ask in [#self-hosting:beeper.com](https://matrix.to/#/#self-hosting:beeper.com).

**Contents:** [What works](#what-works) · [Set up](#set-up) · [Daily use](#daily-use) · [Limitations](#limitations) · [Health and troubleshooting](#health-and-troubleshooting) · [Backup, updates and reset](#backup-updates-and-reset) · [Secrets](#secrets) · [More documentation](#more-documentation)

## What works

| Mark | Meaning |
| --- | --- |
| Yes | Built and in use |
| Partly checked | Built, but not every case has been confirmed with real chats. The [roadmap](ROADMAP.md) lists what is left |
| Experimental | Built, but the result depends on the file and on the app that receives it |
| No | Not supported |

| Feature | Zalo to Beeper | Beeper to Zalo |
| --- | --- | --- |
| Text | Yes | Yes |
| Photos | Yes, or a thumbnail if the photo can't be downloaded | Experimental: HD photo, otherwise a file |
| Videos | Yes, if the file can still be downloaded | Experimental: plays in the chat if it is MP4 (H.264, with AAC or no sound), otherwise a file |
| Voice notes | Yes | Experimental: voice bubble up to 1 MiB after conversion, otherwise a file |
| Files and other audio | Yes, if the file can still be downloaded | Experimental: the original file |
| Stickers | Yes, animated when possible | Experimental: the matching Zalo sticker, otherwise a photo or file |
| Locations | Partly checked. Shown with a map link | No |
| Replies | Partly checked | Partly checked, text only |
| Mentions in groups | Partly checked | Partly checked, text only |
| Reactions ¹ | Partly checked | Partly checked, six emoji |
| Recalled messages (thu hồi) | Partly checked | Partly checked, your own messages only |
| Messages deleted only for you | Partly checked | No |
| Polls in groups ¹ | Partly checked | Partly checked |
| Group members ¹ | Partly checked | No |
| Call alerts ¹ | Partly checked | No. You answer in the Zalo app |
| Read receipts | Best effort | Partly checked. Off by default ² |
| Start a direct chat | Not needed | Partly checked: friends by name. Phone numbers are not checked yet |
| Message history from your phone | Yes | No |
| Typing ¹ | Partly checked | Partly checked. Off by default ² |

¹ Needs the realtime connection (`ZALO_CHAT_STREAM=1`, see [step 5](#5-start-the-bridge)). Without it, group members are still updated, but only every 15 minutes.

² Other people can see it. Turn it on with [`network.send_read_receipts` or `network.send_typing`](docs/configuration.md#options-you-can-change), and change it at any time with [`seen`](#hide-seen-and-typing).

## Set up

These steps are for Linux. They were written from the code of this repository and of `bbctl`. The build, merge and check steps were run. The steps that need a Beeper or Zalo account were not run again for this guide.

### 1. Get what you need

- A Beeper account, and Zalo on a phone that is online.
- [`bbctl`](https://github.com/beeper/bridge-manager#usage), Beeper's tool for self-hosted bridges.
- Git, Python 3, Go 1.27 or newer, and a C compiler such as `gcc`. Go 1.26 also works if you run `export GOEXPERIMENT=jsonv2` before you build.
- Optional: `ffmpeg` and `ffprobe`. Without them, videos and voice notes from Beeper are sent as ordinary files.

You don't need a public address or an open port. The bridge makes all connections itself.

### 2. Build the bridge

```bash
git clone https://github.com/kud3n013/mautrix-zalo.git
```

```bash
cd mautrix-zalo
```

```bash
./build.sh
```

This creates the program `mautrix-zalo` in the same folder. Copy it to a folder in your `PATH`, for example:

```bash
sudo install -m 0755 mautrix-zalo /usr/local/bin/mautrix-zalo
```

To use a container instead, see [Docker](#docker).

### 3. Register with Beeper

Stay in the repository folder for steps 3 and 4.

1. Sign in to Beeper:

   ```bash
   bbctl login
   ```

2. Create the data folder. It will hold the config, the database and the logs:

   ```bash
   mkdir -p "$HOME/.local/share/bbctl/prod/sh-zalo"
   ```

3. Register the bridge and write its config:

   ```bash
   bbctl config --type bridgev2 --param pickle_key="$(python3 -c 'import secrets; print(secrets.token_hex(32))')" --output "$HOME/.local/share/bbctl/prod/sh-zalo/config.yaml" sh-zalo
   ```

Notes on this command:

- It creates a random `pickle_key`, which protects the encryption keys in the database. Create it once and keep it. With a different key, the bridge can't read the keys it has stored.
- Keep the name `sh-zalo`. The commands and paths in this guide use it.
- Put the options before the name. Otherwise it fails with "Too many arguments specified (flags must come before arguments)".
- Run it only once. Running it again can create new tokens, and then the old config stops working.

### 4. Prepare the config

1. Add the Zalo settings:

   ```bash
   python3 scripts/merge_network_config.py "$HOME/.local/share/bbctl/prod/sh-zalo/config.yaml"
   ```

2. Make sure that only you can read the file:

   ```bash
   chmod 0600 "$HOME/.local/share/bbctl/prod/sh-zalo/config.yaml"
   ```

3. Check it. The answer should be `ok` and the path:

   ```bash
   python3 scripts/check_beeper_config.py "$HOME/.local/share/bbctl/prod/sh-zalo/config.yaml"
   ```

Run the check before the first start. When the bridge starts, it adds new options to `config.yaml` and removes an old one. After that, the check reports `provisioning.prefix must stay /_matrix/provision`. You can ignore that one line.

You don't have to change any setting now. The [configuration guide](docs/configuration.md) explains the options and which values must stay as they are.

### 5. Start the bridge

1. Go to the data folder. The database and the log are created in the folder where you start the bridge:

   ```bash
   cd "$HOME/.local/share/bbctl/prod/sh-zalo"
   ```

2. Create the log folder:

   ```bash
   mkdir -p logs
   ```

3. Start the bridge:

   ```bash
   ZALO_CHAT_STREAM=1 mautrix-zalo -c config.yaml
   ```

`ZALO_CHAT_STREAM=1` turns on the realtime connection. It is off by default and still being tested, but these features need it: incoming reactions, polls, call alerts, and quick updates when someone joins or leaves a group. Without it, the bridge asks Zalo for new messages every 30 seconds and can miss some when many arrive at once.

Stop the bridge with Ctrl+C. To keep it running, use [systemd](#systemd) or [Docker](#docker).

`bbctl run` can't start this bridge. It answers "Unsupported bridge type for bbctl run".

### 6. Sign in to Zalo

1. In Beeper, start a chat with `@sh-zalobot:beeper.local`. Zalo does not appear in Beeper's list of chat networks.
2. Send `!zalo login`. The bot sends a QR code.
3. Scan the code with the Zalo app on your phone, and approve the sign-in there.

### 7. Load your history

This starts by itself after you sign in.

1. Keep the phone online and open Zalo. When it asks, tap **Sync** (Đồng bộ).
2. Keep Zalo open on the phone until the bot says that the phone is finished.
3. Wait. The bridge now imports the messages into Beeper by itself, and continues after a restart. The bot sends one message when it is done.

If the sync fails, new messages still arrive. Send `!zalo sync-phone` to try again.

### systemd

`contrib/mautrix-zalo.service` runs the bridge as the user `mautrix-zalo` in `/var/lib/mautrix-zalo`. These steps are not tested here.

1. Create the user and the folder:

   ```bash
   sudo useradd --system --home-dir /var/lib/mautrix-zalo --create-home --shell /usr/sbin/nologin mautrix-zalo
   ```

2. Copy your checked config there:

   ```bash
   sudo install -m 0600 -g mautrix-zalo -o mautrix-zalo "$HOME/.local/share/bbctl/prod/sh-zalo/config.yaml" /var/lib/mautrix-zalo/config.yaml
   ```

3. From the repository folder, install the service:

   ```bash
   sudo install -m 0644 contrib/mautrix-zalo.service /etc/systemd/system/mautrix-zalo.service
   ```

4. The service does not turn on the realtime connection. To turn it on, open an extra settings file:

   ```bash
   sudo systemctl edit mautrix-zalo
   ```

   Add these two lines:

   ```ini
   [Service]
   Environment=ZALO_CHAT_STREAM=1
   ```

5. Start it:

   ```bash
   sudo systemctl enable --now mautrix-zalo
   ```

If you already used the bridge in another folder, stop it there first and move its database too. Never run two copies.

### Docker

No image is published. These steps are not tested here.

1. Build the image in the repository folder. The Dockerfile does not build in a tree that has no `go.mod`:

   ```bash
   docker build -t mautrix-zalo .
   ```

2. Do steps 3 and 4 above on the host. The container does not register the bridge.
3. Start the container:

   ```bash
   docker run --rm -e ZALO_CHAT_STREAM=1 -v "$HOME/.local/share/bbctl/prod/sh-zalo:/data" mautrix-zalo
   ```

The container refuses to start if the config is missing or not prepared. It runs as user ID 1337 and makes that user the owner of everything in the data folder. The image includes FFmpeg.

## Daily use

### Chats

- A chat appears in Beeper when the bridge finds it: friends and groups after you sign in, and other chats when a message arrives or your phone's history has them.
- To open a chat with someone, search for a Zalo friend by name, or enter a phone number. You can also use `!zalo search <name>` and `!zalo start-chat <phone number>`. A number that starts with `0` is read as Vietnamese; write others with `+` and the country code. Searching a friend by name has worked. A phone number and a first message in a new chat are not checked yet.
- Opening a chat sends no message and no friend request. Zalo limits how many phone numbers you can look up, and some people can't be found by their number. Someone who is not your friend may not receive your message.

### Commands

Send commands to the bot's chat. Commands also work inside a bridged chat. The prefix `!zalo` is only required there, but it always works.

| Command | What it does | On your phone |
| --- | --- | --- |
| `!zalo help` | Lists all commands | |
| `!zalo login` | Signs in with a QR code | Scan and approve |
| `!zalo list-logins` | Shows your Zalo login and its ID | |
| `!zalo relogin <login ID>` | Signs in again and keeps your chats. Use the same Zalo account: with another one, the old login and its chats are removed from Beeper | Scan and approve |
| `!zalo logout <login ID>` | Signs out. **With the config that `bbctl` writes, this deletes your Zalo chats from Beeper.** Zalo keeps them | To end the session on Zalo's side as well, remove the PC login in the Zalo app |
| `!zalo sync-phone` | Loads history that is new or was not complete last time | Approve, keep Zalo open |
| `!zalo sync-phone here` | Loads history for one chat. Send it in that chat | Approve, keep Zalo open |
| `!zalo sync-phone full` | Asks for all history again | Approve, keep Zalo open |
| `!zalo sync-phone recover` | Asks for all history again, checks records that were skipped, and only updates chats that have something new. Works only in the bot's chat | Approve, keep Zalo open |
| `!zalo sync-phone report` | Compares the saved history with Beeper and changes nothing | |
| `!zalo sync-phone cancel` | Stops a transfer | |
| `!zalo seen` | Shows whether others see that you read and type, and which chats differ from that | |
| `!zalo seen off <chat name>` | Hides both in one chat. In that chat, leave out the name | |
| `!zalo seen on <chat name>` | Shows that you read in one chat | |
| `!zalo seen reset <chat name>` | Makes one chat follow the general setting again | |
| `!zalo seen off all` | Hides both in all chats that don't have their own setting | |
| `!zalo seen on all` | Shows them again | |
| `!zalo poll <settings>` | Chooses Zalo's settings for the next poll that you create in this group. Send it in the group. See [Polls](#polls) | |
| `!zalo poll` | Shows the chosen settings | |
| `!zalo poll reset` | Forgets them | |
| `!zalo repair-media` | Checks an old notice about a missing attachment. Send it as a reply to that notice | |
| `!zalo repair-media apply` | Tries to replace that notice with the attachment. Send it as a reply too | |

`repair-media` changes a notice only if the bridge can read the original and see that it was not edited. With the config that `bbctl` writes, the bridge deletes old encryption keys, so this usually fails and nothing changes. `!zalo sync-phone full` may bring a new download link.

### Hide seen and typing

Both have worked in a real direct chat, for one chat and for all chats.

**One chat:** send `seen off` and a part of the chat's name to the bot's chat. Capitals and Vietnamese marks don't matter. If several chats match, answer with a number. In a Zalo chat, send `!zalo seen off` without a name. The other people there don't see these commands.

**All chats:** send `seen off all` or `seen on all` to the bot's chat. It works at once, without a restart.

- **`seen off`** hides that you read and type. The bridge doesn't report later what you read in Beeper meanwhile. But once you read a newer message in that chat with "seen" on, Zalo shows the older ones as seen too. The bridge can't prevent that.
- **`seen on`** shows that you read, even if `network.send_read_receipts` is off. Typing also needs `network.send_typing`. If you send it inside a chat, the messages that are already there stay unreported.
- **A chat's own setting always wins.** After `seen off all`, a chat with `seen on` still shows that you read, but not that you type. The bot's answer lists these chats.
- **`seen reset`** removes a chat's own setting, so that it follows the general one again. It works like `seen off`, with a part of the name or inside the chat.

After `seen off all` or `seen on all`, the general setting no longer follows `network.send_read_receipts`. Both commands cover all your Zalo logins. A different Zalo account that you add later starts with the options in the config.

`all` never means a chat with that name. To change such a chat, send the command inside it.

Your choices stay after a restart. They work only for Beeper: the Zalo app on your phone follows its own setting.

A text that starts with `!Zalo`, or with a space before `!zalo`, is not sent to Zalo, so that a mistyped command doesn't reach anyone.

### Reactions, replies and mentions

These are marked "partly checked" [above](#what-works): they are built, but some cases still need a check in both apps.

- **Reactions:** The bridge supports Zalo's six default emoji: 👍 ❤️ 😆 😮 😢 😠. Beeper refuses any other. A person can add several different ones. Zalo also counts repeated taps, but Beeper shows each emoji once. Reactions from before you first turned on the realtime connection are not imported.
- **Replies:** From Beeper, only a text message can quote another message. A photo or file sent as a reply arrives without the quote. If the bridge does not know the original message, your text is sent as an ordinary message. If the original of an incoming reply is not in Beeper, you see the quoted text above it.
- **Mentions:** They are supported in group texts and text replies. Beeper suggests a group's members once the bridge has added them. A mention of you or of everyone (`@All`) in Zalo counts as a mention of you in Beeper. From Beeper, choose `@room` from the list to mention everyone. Typing the word alone does nothing, and Zalo decides whether you are allowed to. These are sent as ordinary text: a mention of yourself, of someone the bridge can't match to a Zalo user, in a direct chat, or in a photo caption.

### Polls

Polls work only in groups, and they need the realtime connection. Showing a poll, voting, creating a poll, an option added later in Zalo, a poll closed in Zalo and hidden results have worked in a real group.

- **Seeing a poll:** A new Zalo poll appears in Beeper as a poll. An older one appears when something next happens to it. While the poll is on screen, Beeper asks the bridge for the results about once a minute, so a vote can take that long to show.
- **Voting:** You can vote, change your vote and withdraw it. If a poll hides its results until you vote, Beeper hides them too, and Zalo doesn't let you change that vote.
- **Creating a poll:** In Beeper Desktop, click **+** next to the message box and choose **Create Poll**. You can allow one choice, or any number of choices. Zalo needs 2 to 30 different options of up to 120 characters, and a question of up to 200. The bridge refuses anything else and gives a reason. For Zalo's other settings, see [below](#poll-settings).
- **Only in Zalo:** adding an option yourself, and closing a poll.
- **Deadline:** when it passes, the poll also ends in Beeper.
- **Anonymous polls:** Beeper shows only the totals. History from your phone can still contain lines about who voted.
- **If Zalo does not confirm** a vote or a new poll, Beeper shows an error, and the bridge does not send it again. Look in Zalo before you repeat it.
- A poll that the bridge can't read is shown as text. History from your phone also shows polls as text. Polls that are already in Beeper as text do not change.

#### Poll settings

Beeper's poll window has only one of Zalo's settings, multiple choice. Choose the others with a command **before** you create the poll. All of them have worked in a real group.

1. In the group, send `!zalo poll` with the settings you want, for example `!zalo poll anonymous 2h`. The bot repeats what the poll will be. The group in Zalo doesn't see this.
2. Create the poll in Beeper as usual, within an hour.

| Word | What it does |
| --- | --- |
| `anonymous` | People can't see who voted |
| `hide-results` | People see the results only after they vote. They can't change their vote then |
| `add-options` | Others can add options. Zalo doesn't allow this together with `hide-results` |
| `pin` | Pins the poll in the group. Zalo may allow only admins to do this |
| `30m`, `2h`, `3d`, `1d12h` | Voting ends that long after you create the poll, at the next full minute |

- What you leave out is off. A new command replaces the one before it.
- The settings are for one poll in that group. The one after it is an ordinary poll again.
- After an hour, the bridge refuses to create a poll there until you send the settings again or send `!zalo poll reset`. This way, a poll that you wanted to be anonymous never goes out with visible voters.
- The bridge reads the new poll from Zalo. If a setting is missing there, or can't be checked, the bot tells you in the chat, usually within seconds.
- If Zalo does not confirm the new poll, the settings are used up. Choose them again before you create another one.

### Deleting messages

- **Deleting your own message in Beeper recalls it in Zalo for everyone.** There is no "delete only for me" from Beeper.
- Beeper hides the message before Zalo answers. If Zalo refuses, for example because it is too late, the bot writes in the chat that the message is still on Zalo.
- You can't recall someone else's message.
- A message that is recalled in Zalo, or removed for everyone by a group admin, disappears from Beeper.
- If you delete a message only for yourself in Zalo, it is also removed from your Beeper. If the other person does that, nothing changes for you.
- Clearing a whole chat in Zalo does not clear it in Beeper.

### Calls

When someone calls you on Zalo, the bridge writes a message in that chat, such as "Incoming voice call. Answer it in the Zalo app." Beeper then notifies you. It is an ordinary message, because Beeper's call button can't open Zalo. The bridge never answers, declines or carries a call.

After the call, a second line gives the result, for example "Missed voice call". For group calls, that line has no duration. In a group, if the bridge can't match the caller to a person in Beeper, the bot writes both lines and names the caller.

Group calls are announced only in groups that are already in Beeper. To turn the alerts off, set `network.call_start_notices: false`.

### Group members

The bridge adds everyone in a group in the background, about 80 people a minute. A group of 1,000 takes more than 10 minutes. After that, it follows people who join and leave. A change that the bridge was not told about is found within about 15 minutes.

Beeper shows a line when one person joins, leaves or is removed. It stays silent about several people at once, and when Zalo marks the change as not shown to the group. Messages from someone who left keep their name and picture.

Leaders of a Zalo community can hide the member list. Beeper then shows only the leaders and the people who write. The bridge removes nobody because of a list that is empty, incomplete or hidden. People whose name Zalo does not give are left out until they write.

## Limitations

- One Beeper user and one Zalo login.
- You can't start a group or send a location. End-to-end encrypted Zalo chats and call audio or video are not supported.
- Files can be up to 100 MiB. Zalo shows a caption only on photos. For other files the caption follows as a separate text, and deleting the file in Beeper recalls both. This has worked in a direct chat and in a group.
- Files that Zalo no longer offers can't be recovered. You see a preview or a notice instead.
- History can only contain what your phone sends. A message that arrives late from history can be missing in the middle of a chat. `!zalo sync-phone report` shows such gaps.
- If the connection breaks at the wrong moment, the bridge can't tell whether Zalo received your message. Beeper then shows "Zalo delivery unconfirmed". Look in Zalo before you send it again. Beeper offers no **Retry** for it, because Zalo might have it already. If Zalo refuses a message, Beeper says that it was not sent, and why if Zalo gives a known reason. If the bridge itself stopped at that moment, this can take a few minutes after it is back.
- Beeper can show the bridge without a Zalo icon, and with the type `bridgev2`. This does not mean that the registration failed.
- The bridge works only with Beeper's server, not with Synapse. It needs the config that `bbctl` writes, including `software: hungry` and `encryption.require: true`.
- hungryserv, Beeper's server, allows only one websocket for each registration. If a second copy connects, the first one is closed with `4001` `conn_replaced` and stops. For the same reason, do not run `bbctl proxy`.

Planned work is in the [roadmap](ROADMAP.md).

## Health and troubleshooting

Ask Beeper how the bridge is doing:

```bash
bbctl whoami
```

When all is well, the line for `sh-zalo` shows `RUNNING` and `remote: CONNECTED`. There is no web page or port to check. The states are:

| State | Meaning | What to do |
| --- | --- | --- |
| `STARTING` | Registered with the reason `SELF_HOST_REGISTERED`, but the bridge has not reported yet | Start the bridge |
| `UNCONFIGURED` | The bridge runs, but nobody is signed in to Zalo | Send `!zalo login` |
| `CONNECTING` | The bridge is opening the Zalo session | Wait |
| `CONNECTED` | The bridge opened your Zalo session | Nothing |
| `BAD_CREDENTIALS` | The saved session is missing, incomplete or belongs to another account | Send `!zalo relogin <login ID>` |
| `UNKNOWN_ERROR` | Zalo did not answer as expected. This includes network errors and a session that Zalo has ended | Restart the bridge. If the state comes back, sign in again |

`CONNECTED` describes the moment when the bridge connected. If Zalo stops answering later, the state stays the same and only the log shows the errors. The [configuration guide](docs/configuration.md#bridge-states) has more states.

**"The bridge didn't respond in time"** in Beeper means that you sent the message while the bridge was away for longer. It was not sent to Zalo. Once the bridge is connected again, use **Retry** on the message. Messages from Zalo arrive by themselves.

The log is `./logs/bridge.log` in the data folder. It has one JSON record per line. It can contain account and chat IDs, so don't share it without checking it.

| Problem | Likely cause and solution |
| --- | --- |
| The bridge is not in the `bbctl whoami` list | Beeper can hide a bridge that is not connected. Start it and look again |
| The state stays at `STARTING` | The bridge is not running, or it can't reach Beeper. Look at the log |
| It stops at once with an error about the log file | Create the folder with `mkdir -p logs` |
| It stops with `conn_replaced` in the log | A second copy uses the same registration. Keep only one. It stops without an error code, so the systemd service does not start it again |
| Errors about room membership after you registered again | An old database is still there. See [Reset](#reset) |
| `as_token was not accepted` | The config has old tokens, or the bridge was deleted on Beeper. See [registration](docs/configuration.md#registration) |
| Messages sent during a start are rejected | Set `bridge.send_reconnect_wait: 30s` ([details](docs/configuration.md#options-you-can-change)) |
| No reactions or call alerts | Start the bridge with `ZALO_CHAT_STREAM=1` |
| Messages arrive late | Without the realtime connection, a delay of 30 seconds is normal |
| A chat or some history is missing | Send `!zalo sync-phone report`, then `!zalo sync-phone` |
| Videos or voice notes arrive as files | Install `ffmpeg` and `ffprobe`, or use the Docker image. Some formats are always sent as files |

## Backup, updates and reset

### Backup

You need two files from the data folder: `config.yaml` and the database `sh-zalo.db`. They belong together, because the `pickle_key` in the config unlocks keys in the database.

Copy the database with the `sqlite3` program, which is safe while the bridge runs. Run this in the data folder:

```bash
sqlite3 sh-zalo.db ".backup 'sh-zalo-backup.db'"
```

```bash
chmod 0600 sh-zalo-backup.db
```

Store the copies outside the data folder, because `bbctl delete` removes that folder. Treat them as secrets. Going back to an old backup has not been tested.

### Update

1. Make a backup.
2. Get the new version, in the repository folder:

   ```bash
   git pull
   ```

3. Build and install it as in [step 2](#2-build-the-bridge).
4. Stop the bridge, wait until it has ended, and start it again.

Don't restart while a sign-in is running. The phone would approve it, but nobody would receive the answer.

### Reset

This removes the bridge and its chats from Beeper. Your chats in Zalo stay.

1. Stop the bridge.
2. Copy anything you want to keep out of the data folder.
3. Delete the bridge. The command asks before it continues:

   ```bash
   bbctl delete sh-zalo
   ```

4. Remove what is left. The command deletes the whole folder `~/.local/share/bbctl/prod/sh-zalo`. If you use another folder, such as `/var/lib/mautrix-zalo`, or set `database_dir` in `bbctl`, delete `config.yaml` and the files `sh-zalo.db`, `sh-zalo.db-wal` and `sh-zalo.db-shm` yourself.
5. To start again, go back to [step 3](#3-register-with-beeper).

An old database does not work with a new registration. Deleting the bridge in the Beeper app does not delete these files either.

## Secrets

Anyone who has `config.yaml` or the database can act as your bridge and read your chats. Keep both private, with mode `0600`, and never commit them.

| Secret | Where it is |
| --- | --- |
| Your Beeper access token, used by `bbctl` | `$HOME/.config/bbctl/config.json` |
| The bridge's tokens, `as_token` and `hs_token` | `config.yaml` |
| The asmux login token (`provisioning.shared_secret`, `public_media.signing_key`) | `config.yaml` |
| `encryption.pickle_key` | `config.yaml` |
| Your Zalo session, including the cookie `zpw_sek` | The database |
| Imported messages, and messages that wait to be delivered | The database |

- `bbctl whoami` is safe to use for a status check, but don't share the output of `bbctl whoami --raw` or `bbctl register --get --json sh-zalo`. Both contain tokens.
- The bridge gets the `zpw_sek` cookie itself when you sign in. You never have to copy a cookie from a browser.

### Files

| Path | What it is |
| --- | --- |
| `$HOME/.local/share/bbctl/prod/sh-zalo/` | The data folder in this guide |
| `config.yaml` | The config |
| `sh-zalo.db`, `sh-zalo.db-wal`, `sh-zalo.db-shm` | The database, from the config value `file:sh-zalo.db?_txlock=immediate` |
| `logs/bridge.log` | The log. Up to 100 MB per file, and 10 old files |

If `database_dir` is set in `bbctl`'s own config, the database is `sh-zalo-sh-zalo.db` in that folder instead. In the container, the data folder is `/data`.

## More documentation

| Document | For whom |
| --- | --- |
| [Configuration](docs/configuration.md) | You want to change a setting, or need details about the registration and states |
| [Architecture](docs/architecture.md) | You want to know how the bridge stores, retries and orders messages |
| [Zalo protocol](docs/zalo-protocol.md) | You work on the Zalo side: requests, signals, and how sure we are of each |
| [Development](docs/development.md) | You want to build, test or change the bridge |
| [Roadmap](ROADMAP.md) | You want to know what is planned and what still needs a check |

Do not modify bridge-manager to add this bridge: it needs no `zalo` template and no entry in `officialBridges`. The port `4000` in the config is also correct as it is, although the connector's own default is `29342`.

License: Apache-2.0 ([LICENSE](LICENSE)).
