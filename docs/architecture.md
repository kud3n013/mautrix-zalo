# Architecture

This document is for people who work on the bridge or want to know why a message is late, waiting or missing. It describes how the bridge receives, stores, sends and imports messages. What Zalo's side looks like is in the [protocol notes](zalo-protocol.md). To use the bridge, you only need the [README](../README.md).

- [Overview](#overview)
- [Stored data](#stored-data)
- [Receiving messages](#receiving-messages)
- [Sending messages](#sending-messages)
- [Media](#media)
- [Phone history](#phone-history)
- [Recalls, reactions and calls](#recalls-reactions-and-calls)
- [Group members](#group-members)
- [Start, stop and errors](#start-stop-and-errors)

## Overview

The bridge is one Go program in the foreground. It uses the Matrix framework `bridgev2` from mautrix-go.

| Side | Connection |
| --- | --- |
| Beeper | One websocket to hungryserv, Beeper's server, opened by the bridge. Beeper never connects to the bridge |
| Zalo | HTTPS requests with a Zalo PC session. One websocket, shared by the realtime connection and the phone history transfer |

The Zalo websocket is always open only with `ZALO_CHAT_STREAM=1`. Without it, the bridge opens one just for a history transfer.

| Package | Task |
| --- | --- |
| `cmd/mautrix-zalo` | The program |
| `pkg/connector` | Connects `bridgev2` with Zalo: login, chats, messages, commands |
| `pkg/zalolib` | Zalo encryption, and reading and writing of Zalo messages |
| `pkg/phonesync` | The Zalo websocket and the phone history transfer |
| `pkg/netpolicy` | The only package that may use `net/http`. It limits which hosts the bridge can reach |

The bridge finds friends and joined groups when it connects. It finds other chats through new messages and phone history. Every chat has its own Matrix room for each login.

## Stored data

Everything is in the bridge's SQLite database. The Zalo session is there too, in the login's metadata, so that there is no second secret file to forget. Besides the framework's tables, the connector has these:

| Table | Contents |
| --- | --- |
| `zalo_resume` | The position in the realtime stream, and whether the first snapshot is done |
| `zalo_inbox` | Items from Zalo. The content is cleared after delivery |
| `zalo_outbox` | Messages from Beeper on their way to Zalo |
| `zalo_message_alias` | Which client ID and server ID belong to the same message |
| `zalo_recall` | Messages that were recalled or deleted |
| `zalo_poll` | Which Beeper message shows a poll, the order of its options, which answer belongs to which Zalo option, and the deadline |
| `zalo_poll_send` | Polls created in Beeper, so that none is created twice. Also their settings, until the bridge has checked them in Zalo |
| `zalo_poll_settings` | For each group, the settings from the `poll` command that wait for the next poll |
| `zalo_seen_choice` | For each chat, what the `seen` command chose, up to where you read while it was hidden, and since when it is shown again. A chat without a choice has a row too once you read something there while it was hidden |
| `zalo_seen_general` | For each login, what `seen off all` or `seen on all` chose, and since when seen is shown again |
| `zalo_phone_history` | Imported history. It stays after the import |
| `zalo_phone_progress` | For each chat, up to where the history transfer is complete |

Waiting work can contain message text, signed download links and the keys of Matrix files. Keep the database private.

**Message identity.** Zalo gives a message a server ID, and the sender's app gives it a client ID. A client ID is a time in milliseconds, so two people can use the same one. When only a client ID is known, the bridge also looks at the sender. Live messages and imported history use the same IDs, so a message that arrives both ways appears once.

## Receiving messages

There are two sources. Both write to `zalo_inbox`.

| | Snapshot | Realtime stream |
| --- | --- | --- |
| Source | HTTP `get-last-msgs` | Zalo websocket |
| When | Every `network.poll_interval_seconds`, at least 30 seconds | At once |
| On | Always | With `ZALO_CHAT_STREAM=1` |
| Weak point | Can miss messages when many arrive at once | New, still being tested |

**First snapshot.** It is the baseline: its messages count as already known. Messages that were sent after polling started are delivered all the same. Later snapshots deliver whatever is new, also after a restart. After each snapshot the bridge also asks for read positions with `get-last-seen`.

**Stream pages.** On the first login, the stream waits until the first snapshot is saved. A page and the new stream position are saved in one transaction, before the next page is requested. If a page can't be saved, the old position stays. If a pull with several pages is interrupted, the bridge keeps the IDs that it needs for the next page.

**Order after a connection loss.** The bridge saves the pages of the stream and the snapshot first, and then delivers everything sorted by time. It starts delivering after the last recovery page, or after 15 seconds. A message that is found after newer ones have reached Beeper can still appear late.

**Delivery to Beeper.** A worker runs every 5 seconds and whenever something new is saved. It takes up to 256 items at a time. An item is finished only when the bridge has saved which Matrix event belongs to it. Until then it is tried again.

**Order within a chat.** Messages reach Beeper in the order in which they were sent. If one fails, the later ones in that chat wait for it, and so do reactions and recalls. Other chats go on. The column `hold` in `zalo_inbox` stores this.

| Failure | Next attempt | How long the chat waits |
| --- | --- | --- |
| Beeper can't be reached, or limits requests | After 30 seconds | Until Beeper is back |
| Beeper refuses the message | After 5, 15 and 30 seconds | 4 attempts, about a minute |
| Beeper works, but this message fails for an unclear reason | After 5, 15, 30 and then every 60 seconds | 15 attempts, about 12 minutes |
| A photo, file or sticker can't be loaded, while Zalo works | After 15 and 30 seconds | 3 attempts, usually about a minute. A slow server can take longer |

After that the chat goes on without the message. It is still tried every 5 minutes, and then appears late. Phone history leaves out messages that are still waiting here. A read position from Zalo for a message that is not in Beeper yet is not kept.

**Repeated attempts.** Beeper can have a message although its answer was lost. Every attempt for the same message therefore uses the same transaction ID, a hash of the room, login, chat, message and part. A server that follows the Matrix specification then returns the first event. Beeper's server does this for a request that is repeated at once. How long it remembers is [not known yet](reliability-test.md#check-repeated-requests-to-beeper). Reactions, edits and removals have no such ID.

**Reconnecting.** The websocket retries after 1 second, then waits longer each time, up to 30 seconds. It sends a ping every 15 seconds. If the stream stops as a whole, it starts again after 1 second to 1 minute.

## Sending messages

Each message from Beeper is saved in `zalo_outbox` before it is sent, with its Matrix event ID and a new client ID. The final text, its mentions and its quote are saved too, so a retry sends the same message.

This starts when the bridge receives the message. If the bridge is away for minutes, Beeper's server marks the messages from that time as failed and never passes them on. See the [test results](reliability-test.md#results).

| State | Meaning | Next |
| --- | --- | --- |
| `queued` | Saved, certainly not sent | The worker tries again |
| `uncertain` | The send has started, and no answer is known | Never sent again. Can be confirmed by an echo |
| `accepted` | Zalo gave the message an ID | The bridge links it with the Matrix event |
| `done` | Linked | Nothing |
| `rejected` | An attachment failed for good, or Zalo refused the message | Nothing. No message was sent |
| `held` | The caption of an attachment that Zalo has not accepted yet | Becomes `queued` when the attachment is accepted |

The state changes to `uncertain` *before* the request goes out. If the bridge stops at that moment, it can't send the message twice. Only when the connection to Zalo could not be opened at all does the message go back to `queued`. If Zalo answers with an error, the message was not sent, and Beeper shows the reason. Error 1, or an error together with a message ID, does not count as a refusal. In every other case Beeper shows "Zalo delivery unconfirmed. Check the conversation before resending.", and the log has the cause ("Zalo did not confirm a message").

**Interrupted sends.** If the bridge stops during a request, or Beeper can't be reached at the end of it, Beeper gets that message later. After a restart the bridge first waits for an echo: 2 minutes after the realtime connection has caught up, or 10 minutes if only the snapshot works. The column `told` makes sure that each message is reported once. If an echo arrives after the report, Beeper shows the message as delivered.

**Captions.** A photo carries its caption. For any other file the caption is a separate text with its own row, saved together with the file. It goes out right after the file, before later messages. If the file is rejected, so is the caption. If the file stays `uncertain`, the caption waits for the echo of the file and does not hold up the chat. If Zalo refuses the caption or does not confirm it, the bridge writes a notice in the chat and does not send it again. A late echo leads to a second notice that the caption has arrived. Beeper shows both as one message, so the text has a row without a Matrix event in the message table. This keeps phone history from adding it again. A reaction in Zalo to the caption alone is not shown.

**Echo.** Zalo also sends your own messages back. An echo can confirm an `uncertain` message if all of these match:

- the login, the chat and the client ID,
- a valid server message ID and time,
- for text: exactly the same text,
- for media: your own account and the same kind of media.

Two messages are never matched by their text alone.

**Worker.** It runs every 10 seconds and takes 100 messages at a time. Within a chat, messages go out in order. One blocked chat does not stop the others.

**During startup.** All this needs an established Zalo session. While the bridge starts, `bridgev2` can reject a message before it reaches the outbox. The option [`bridge.send_reconnect_wait`](configuration.md#options-you-can-change) makes it wait.

## Media

### From Beeper to Zalo

Files can be up to 100 MiB and are uploaded in parts of 1 MiB. Uploading alone does not create a message in the chat. The upload can therefore start again from the beginning after a failure or restart.

Before the message is sent, the bridge replaces the saved Matrix file keys with only the kind of media, such as `media:photo`. Older saved attachments without this kind are never sent again.

| Media | Sent as | Otherwise |
| --- | --- | --- |
| Photo | HD photo, if the bridge can read the image | File |
| Video | Zalo video, if it is MP4 with H.264, and AAC or no audio, and a preview could be made | The original file |
| Voice note | Zalo voice bubble: converted to AAC, mono, 64 kbit/s, up to 1 MiB | The original file |
| Sticker | Zalo sticker, if the ID and the image match Zalo's catalog | Photo, then file |
| Anything else | The original file | |

Video and voice need `ffmpeg` and `ffprobe` with support for the `fd` protocol. Zalo reports the address of an uploaded file over the websocket or in a repeated answer to the last part. The bridge waits up to 2 minutes for it, and sends the last part again if needed. It never sends the final message twice.

### From Zalo to Beeper

Live attachments and stickers stay in the inbox when a download from Zalo or an upload to Beeper fails for a moment. The waits between attempts are 15, 30, 60, 120, 240 and then 300 seconds. If a link has expired or the content is not supported, the chat shows a preview or a notice instead. A file that arrives but does not play on your device is not sent again.

**Stickers.** The bridge keeps GIF and animated WebP files as they are. Zalo also has stickers as a PNG strip with 2 to 150 square frames side by side. The bridge turns these into a looping GIF, with the time per frame from Zalo's catalog, or 250 ms. If that is not possible, it uses a still image.

**Avatars.** The bridge's bot uploads the profile pictures. If one fails, the bridge tries again after 30 minutes.

## Phone history

Zalo PC can ask the phone for old messages (Sync V2). The bridge does the same. You must approve each request on the phone.

### Transfer

1. The bridge asks the phone for its list of chats, then for the messages. If the phone goes quiet partway, it asks up to two more times for the chats that are missing.
2. The messages are saved in `zalo_phone_history`.
3. For each chat that arrived completely and without warnings, the bridge remembers the end point. The next `sync-phone` continues from there. It asks for the last millisecond again, so that nothing with the same time is lost.

| Limit | Value |
| --- | --- |
| Whole transfer | 3 hours |
| Approval on the phone | 5 minutes |

A record without an ID, a time or a sender that can be verified is skipped, because the bridge can't place it. The bridge counts skipped records by reason. `sync-phone recover` requests everything again and queues only chats that have new messages, which can include recent ones. Recalled and deleted messages are not imported.

### First sync

After you sign in, the transfer starts by itself, unless `network.phone_sync_on_login` is `false`. Its stage is saved, so a restart continues it. The bridge makes up to 3 attempts, 30 seconds apart. It does not try again if you declined, or if Zalo does not offer the transfer.

Then the import into Beeper runs. The bridge checks it every 30 seconds and sends the final message when nothing has been open in two checks in a row. It also ends if nothing has moved for 3 hours, or if after 10 minutes only chats are left that can't become rooms.

### Import into Beeper

- A new chat gets its newest messages at once. The backfill queue loads the older ones in pages.
- An existing chat catches up from old to new, in pages of up to `backfill.max_catchup_messages`.
- Existing rooms and messages are used again. An import never moves or replaces a message that is already in Beeper.
- The bridge does not insert messages into the middle of an existing chat, because their order and notifications have not been verified. `sync-phone report` counts them.
- A message without a saved Matrix event is a hint, not proof that it is missing in Beeper.
- Messages that were imported before a feature existed don't get it later. For example, old imports have no quotes.

**Attachments.** A failed attachment is tried again after 2 and 8 seconds, with at most 20 seconds of extra waiting for each page. What happens next depends on the page:

| Page | If the attachment still fails |
| --- | --- |
| New chat or catching up | A notice takes its place |
| Older page from the queue | The page stops before the attachment, and the next request continues there |

An older page does not wait forever. If Zalo can be reached but the link still fails, a notice takes its place after 3 requests, or after the first one if the message is more than 30 days old. A link that has expired, or that points to a server Zalo has shut down, gets a preview or notice at once.

### Check and repair

`sync-phone report` compares the saved history with the bridge's records. It also looks at up to 25 attachments in Beeper to find notices, and counts messages that are waiting. It changes nothing.

`repair-media` replaces one old notice with the attachment, as an edit. It first makes sure that the original event is the bridge's own notice and was never edited. If the bridge can't decrypt the event or ask for its edits, it changes nothing. This is the normal case with `encryption.delete_keys.ratchet_on_decrypt: true`, which `bbctl` writes.

## Recalls, reactions and calls

| Item | Behavior |
| --- | --- |
| Recall from Zalo | Saved together with its target. Later copies of the message are skipped. Waits up to 30 minutes for a message that is not in Beeper yet |
| Recall from Beeper | One attempt, no retry. If Zalo refuses, the bot writes in the chat |
| Reaction from Zalo | Read only from the realtime stream. Waits up to 10 minutes for its message. Reactions from before the first use are ignored |
| Reaction from Beeper | Tried once more after a timeout or Zalo's error code 112 |
| Read receipt from Beeper | Only if seen is shown for the chat, see below. One attempt. After an error the next receipt covers the same messages again |
| Typing from Beeper | Only with `network.send_typing`, and never with `seen off` for the chat or `seen off all`. At most once every 10 seconds for each chat, without a retry |
| Typing from Zalo | Read only from the realtime stream, shown for 10 seconds, and only in chats that are already in Beeper |
| Call alert | Only for a call that started to ring at most 60 seconds ago. Each call gives one alert |

**Seen in a chat.** The chat's own choice comes first, then the general one from `seen off all` or `seen on all`, then `network.send_read_receipts`. For every receipt and typing signal the bridge reads the choices from the database in one query. If that fails, it sends nothing. A receipt can wait while a command already runs, so the time of reading counts: what was read before the chat was shown again is not reported. Commands save everything in one transaction, or nothing. An older version of the bridge ignores the general choice and follows the config.

Beeper is told what the config allows, not what the commands chose. Otherwise `seen off all` would send an event to every room.

The details are in the protocol notes: [recalls](zalo-protocol.md#recalled-and-deleted-messages) and [calls](zalo-protocol.md#call-signals).

## Group members

The bridge adds members 10 at a time, owner and admins first, and loads unknown profiles 50 at a time. It compares the group versions 1 minute after it connects and then every 15 minutes, and loads only groups that changed. With the realtime stream it also reacts to signals.

It never removes a person because of an incomplete list. The rules are in the [protocol notes](zalo-protocol.md#group-members).

## Start, stop and errors

- **Start.** The bridge opens the saved session, reads the chat list and reports `CONNECTED`. Then polling, delivery and an interrupted first sync begin.
- **Stop.** SIGTERM or Ctrl+C stops it with exit code 0. Saved work continues at the next start.
- **Second copy.** hungryserv closes the older websocket with `4001` `conn_replaced`. That copy also stops with exit code 0, so a service with `Restart=on-failure` does not start it again.
- **Errors after connecting.** A failed poll or a broken stream is written to the log and tried again. The reported state stays `CONNECTED`.
- **Sign-out.** `!zalo logout` removes the login from the bridge. It does not end the session on Zalo's side.
- **Sign-in.** The bridge offers only the QR code. The code for a login with a copied cookie exists but is not offered. The QR code is valid for the time that Zalo gives, or 180 seconds. A restart ends a sign-in that is running.
- **Logs.** The log level is `debug`. The log can contain account and chat IDs, so check it before you share it.

The meaning of each state is in the [configuration guide](configuration.md#bridge-states).
