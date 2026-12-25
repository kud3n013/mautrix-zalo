# Zalo PC protocol notes

This document is for people who work on the Zalo side of the bridge. It records what is known about Zalo's requests and signals, and how sure we are. The connector uses the HTTP and WebSocket services of Zalo PC. How the bridge stores and delivers messages is in [architecture](architecture.md).

- [How sure we are](#how-sure-we-are)
- [Evidence used](#evidence-used)
- [Desktop QR login contract](#desktop-qr-login-contract)
- [Chat and history transport](#chat-and-history-transport)
- [Replies](#replies)
- [Group members](#group-members)
- [Mentions](#mentions)
- [Recalled and deleted messages](#recalled-and-deleted-messages)
- [Polls](#polls)
- [Call signals](#call-signals)
- [Finding people](#finding-people)
- [Locations](#locations)
- [Read receipts](#read-receipts)
- [Typing](#typing)
- [Attachments](#attachments)

## How sure we are

Each section says where its facts come from. These words have a fixed meaning:

| Words | Meaning |
| --- | --- |
| Seen, confirmed | It happened with a real account |
| From the web client, from another client | Read in that client's code. The bridge has not necessarily seen it |
| Not seen yet | Built from code or other sources, and still waiting for a real case |
| Unknown, assumed | No source explains it. The bridge guesses carefully or does nothing |

For sending there is one general rule: `error_code: 0` does not prove that a quote, a mention or a recall worked. Check the result in the Zalo app.

Summary of what has been seen. The [roadmap](../ROADMAP.md) has the full status.

| Area | Seen with a real account | Not seen yet |
| --- | --- | --- |
| Login, group directory | Yes | |
| Replies | Both directions, in a group | A reply from Beeper in a direct chat |
| Group members | The import, and the check of the group versions | A signal for one person who joins or leaves |
| Mentions | From Beeper: reported working in a test group on 22 December 2026. From Zalo: in a text and in a reply | One from Beeper in a text reply |
| Recalls | Your own messages, both directions. By the other person in a direct chat and in a group | A refusal |
| Deletions | One, only for this account, in a group | For everyone, by a group admin |
| Polls | Poll messages in groups, reading a poll, votes, one poll created in Beeper, results in Beeper, an added option, a poll closed in Zalo, an anonymous one, one with hidden results, and the settings of a poll created in Beeper, including a pin | A poll control |
| Calls | A direct video call that was answered, a voice call that was cancelled, and group calls that were missed, answered and declined | A direct call that was declined |

## Evidence used

- Official package redirect: <https://zalo.me/download/zalo-pc?utm=90000&client_type=mac&os_version=11>
- Downloaded artifact: `ZaloSetup-universal-26.12.10.dmg`, version `26.12.10`
- The bundle is a universal Mach-O containing an x86_64 slice.
- SHA-256: `6ab12a334cbfd57830aad367343e4f066bfa0c35bebd20f0f853e7c54bb07112`
- Independent protocol reference: <https://github.com/ctdoteam1110/ctdozlite> (`ctdozlite` below)
- Additional endpoint index: <https://github.com/vnuh05/ReZalo>
- The code of Zalo's current web client, and `zalo-for-linux` for calls

The Android Craft Anything study and ADB device checks provide comparison data. Runtime traffic uses the PC session. The group directory and session bootstrap have also been checked against a live account.

The current DMG's embedded configuration reports `apiVersion: 699` and `apiType: 30`. The connector uses those values as `zpw_ver` and `zpw_type`.

## Desktop QR login contract

The desktop login uses a QR code. The bridge does the same:

1. `GET {auth}/api/login/reqqr` with the IMEI, computer name, language, client time, type, and client version. This creates the QR ticket.
2. Poll the returned `chk_wait_scan` URL until the phone scans the QR code.
3. Poll `chk_wait_cfirm` until the phone confirms the login. The response sets the cookie `zpw_sek`.
4. Call `getLoginInfo` with that cookie and the same device identity. The answer has the encrypted session metadata.

```text
GET https://wpa.zaloapp.com/api/login/getLoginInfo
GET https://wpa.chat.zalo.me/api/login/getLoginInfo
```

The request uses Zalo's parameter-cipher v2:

1. Build `zcid` with AES-256-CBC and the PC client constant.
2. Generate `zcid_ext`.
3. Derive the AES key from the even/odd hex characters of `md5(zcid_ext)` and `zcid`.
4. Encrypt the JSON request parameters.
5. Add the `getlogininfo` sign key and the current `zpw_ver`/`zpw_type` values.

A successful response supplies `zpw_enk`, the numeric user ID, the display name, and a service map. `zpw_enk` is decoded into the AES key for authenticated request payloads. The original `zpw_sek` remains both a cookie and an authentication header.

## Chat and history transport

**Contacts and groups.** `getfriends` and profile lookup give the direct contacts. The PC group directory uses `getlg/v4`, and then `getmg-v2` with zero versions for names and members. A group ID has the prefix `g` inside the bridge, and is a bare `grid` on the wire.

**Sending text.** Direct texts use `sms`, and group texts use `group/sendmsg`. A non-zero `error_code` means that Zalo did not take the text. The web client explains 119 to 130, 161, 164 and 243, for example 164: you are no longer in the group. The bridge shows these reasons in Beeper. No real refusal has been recorded yet.

**Snapshot.** HTTP `get-last-msgs` gives the baseline and the regular check. The read state from `get-last-seen` is best effort. Command 12009 requires a JSON-encoded `param` with the lists `group` and `oneone`. They contain bare conversation IDs, up to 50 each.

**Stream.** With `ZALO_CHAT_STREAM=1`, the authenticated socket pulls the chat queues that the server advertises. A 533 announcement of missing IDs triggers a 570 request. Each parsed page and its checkpoint are saved together before the next request. A rejected page leaves the previous checkpoint as it was.

How long the server keeps messages for a replay, and what happens when a cursor expires, still need live outage tests.

**Phone history.** Sync V2 requires approval on the phone. Only a completed transfer without warnings moves the boundary of a chat forward. Senders that can't be resolved and transfer limits are reported. Imported and live messages share the same client and server ID aliases, scoped to the sender, and the same media conversion.

Ordinary bridgev2 backfill leaves out events that fall inside an existing timeline. A missing mapping alone cannot prove that a message was never delivered.

## Replies

Evidence: confirmed in both directions in a group. The direct endpoint has not been confirmed.

| | Direct | Group |
| --- | --- | --- |
| Host and path | chat host, `/api/message/quote` (command 11771) | group host, `/api/group/quote` (11197) |

Text that quotes a message adds these fields to the usual text parameters: `qmsgOwner`, `qmsgId`, `qmsgCliId`, `qmsgTs`, `qmsgType` and `qmsg`.

- `qmsgOwner` must be the sender's real user ID.
- `qmsgId` is the server ID, and `qmsgCliId` the sender's client ID.
- The bridge sends every quote as type 1 with a text preview.

Zalo also answers `error_code: 0` for wrong IDs, and the phone then shows an ordinary message.

An incoming item carries `quote` with `globalMsgId`, `cliMsgId` and `msg`. Sync V2 has the same data in the message metadata.

## Group members

Evidence: the web client and `ctdozlite` read the list the same way. The import has worked. A real `leave` and `join` were applied within a second on 24 December 2026.

`getmg-v2` lists a group's members in `memVerList` as `<uid>_<version>` strings. Beside it are `creatorId`, `adminIds`, `totalMember` and `setting`.

The bridge has no limit on the size of a group. WhatsApp's bridge, whose groups also reach about 1,000 people, has no limit by default either. Members are added 10 at a time, and unknown profiles are loaded 50 at a time.

### Signals

A change arrives as an item in the control queue, in the same list as the call signals, with `content.act_type: "group"`. This comes from the web client's code.

| `content.act` | Meaning |
| --- | --- |
| `join` | The people in `updateMembers` joined or were added |
| `leave`, `remove_member` | They left or were removed |
| `block_member` | They were blocked. The web client changes the member list only when `remove_member` arrives, so the bridge only checks the group |

`content.data` is an object or a JSON string with these fields:

| Field | Meaning |
| --- | --- |
| `groupId` or `group_id` | The group |
| `updateMembers` | A list of `{id, dName, avatar, type}` |
| `sourceId` | The person who did it |
| `totalMembers`, `version` | The group's new size and version |
| `time` | Milliseconds |

The bridge applies a signal that is at most 5 minutes old. An older one can be a replay, so it only starts a check. So does one that names this account.

### Check

`getlg/v4` returns a version for every group. Each group signal carries the group's new version, and the web client loads only the groups whose version differs from its own.

The bridge does the same a minute after it connects and then every 15 minutes. This is one request if nothing has changed. The versions inside `memVerList` belong to the people's profiles and are not used.

### Removal

The bridge removes a person after a recent `leave` or `remove_member` that names them, or when a complete list does not have them. A list is complete only if all of these are true:

- It has exactly `totalMember` entries.
- This account is on it.
- `setting.lockViewMember`, which hides members from ordinary members, is off.

A signal wins over a list that was requested up to a minute after it, and an older list never replaces a newer one. This account is never removed.

### Short lists

After the first import of 69 groups, four lists were far too short: 2 of 110 members, 8 of 148, 2 of 604 and 4 of 992.

The likely cause is a limit that Zalo offers for communities. According to [Zalo's help](https://help.zalo.me/huong-dan/chuyen-muc/tro-chuyen-nhom/quyen-xem-danh-sach-thanh-vien/), leaders can choose that ordinary members see only the leaders, can mention only them, and cannot see who joins or leaves.

The web client reloads a group when `lockViewMember` changes. If the group is locked and the list lacks a new admin, it adds them itself. The server must therefore be shortening the list. The log did not have the setting when these groups were first loaded. A later check counted four groups as `hidden`, which fits this cause.

The bridge does not look for the hidden members in another way. Leaders and people who write are listed, and nobody is removed because of a short list.

`getgi/v2` (command 11162) returns members page by page in `currentMems` and `admins`, with `mpage`, `mcount` and `hasMoreMember`. The bridge does not use it:

- The web client asks for a next page only if the previous page had `hasMoreMember: 1`, never because `memVerList` is short.
- It has also retired that path. Its defaults are `enable_flow_v2: true` and `drop_legacy_ginfo_api: 1`, and then `getmg-v2` is its only source.

### Notices

Zalo shows a line in the chat when someone joins, leaves or is removed. Beeper shows one too if a recent signal names a single person. The web client shows no line if the signal has `hideGroupInfo`, and neither does the bridge. Zalo also lets people leave without telling the group: only its leaders learn about it. That sets the same field: on 25 December 2026 a normal departure had it off and a silent one had it on.

A person who leaves is the sender of the change, so that Beeper says they left. The bridge bot removes the others.

### Log lines

| Line | Contents |
| --- | --- |
| "Updated Zalo group members" | The counts for one group. `skipped` are people without a name. `unlisted` is how many more members Zalo counts than it lists. `hidden` is `lockViewMember`. `group_type` and `group_sub_type` are Zalo's own codes, whose meaning is not confirmed |
| "Checked Zalo group members" | The number of groups whose list is `complete`, `hidden`, `short` without being hidden, or `missing` |
| "Zalo group member signal" | The act, age, counts and key names of each signal. `hidden` is `hideGroupInfo` |

## Mentions

Evidence: this section follows the web client's code. Mentions from Beeper were reported working in a test group. Mentions of this account from Zalo, in a text and in a reply, arrived on 24 December 2026.

Only group messages have mentions. Beeper can mention only people who are in the Matrix room, so the room follows the group's member list (see [Group members](#group-members)).

### Sending mentions

A group text with mentions uses `/api/group/mention` (command 11198) on the group host. Its parameters are `grid`, `message`, `clientId`, `mentionInfo`, `language` and `visibility`. It has no `imei`, unlike an ordinary group text. A quoting text stays on `/api/group/quote` and adds `mentionInfo`.

`mentionInfo` is a JSON string holding a list of `{pos, len, uid, type}`:

- `pos` and `len` count UTF-16 code units, as JavaScript does. The range includes the `@`.
- `uid` is the user's real ID, with `type` 0. Everyone is `uid` "-1" with `type` 1, and the text in that range is `@All`.

The web client offers `@All` to group owners and admins, and to members of small groups. What the server does with one from anybody else is unknown.

Photo and file captions can also carry `mentionInfo`. The bridge does not send it.

The outbox stores the final text and its `mentionInfo` together, so a retry after a restart sends the same mention.

### Receiving mentions

An incoming item carries the same list as `mentions`. When its content is an object, the offsets refer to `title`. The offsets come from the sender's client. A range that is outside the text, splits an emoji or overlaps another range is ignored, and its text stays plain.

Sync V2 has the same list in the message metadata. User IDs there can be global ones that must be resolved first.

### In Beeper

- A mentioned user becomes a link to that user. `m.mentions` names the people, and this account for `@All`.
- The bridge does not send a room mention for `@All`. This account is the only real user in the room, and naming it does not depend on the room's power levels.
- Groups let every member mention the room, because Beeper hides `@room` otherwise.
- Imported history has links and an empty `m.mentions`, so it never notifies.

## Recalled and deleted messages

Recall and delete are separate actions in Zalo. A recall (thu hồi) removes a message for everyone and leaves a visible mark. A delete normally hides it only for the person who deleted it, without a mark, and everyone else keeps it.

| | Recall | Delete for me | Admin delete for everyone |
| --- | --- | --- | --- |
| Request | `/api/message/undo`, `/api/group/undomsg` | `/api/message/delete`, `/api/group/deletemsg` with `onlyMe: 1` | the same delete endpoints with `onlyMe: 0` |
| Incoming item | `chat.undo` | `chat.delete`, `actionType` not 1 | `chat.delete`, `actionType` 1 |
| In Beeper | removed, with the client's deleted marker | removed only for this account, without a marker | removed, with the client's deleted marker |
| Sent by the bridge | yes, for your own messages | never | never |
| Evidence | confirmed in a group, for your own messages and for another person's | confirmed for one message in a group | not seen yet |

`onlyMe` and `actionType` have opposite meanings for the value 1. The bridge never calls a delete endpoint, and a refused recall does not fall back to one: `onlyMe: 1` would hide the message here while the recipient keeps it.

### Recall

These shapes come from the current Zalo web client. A second client implementation uses the same requests, and also sends `imei` in direct chats.

| | Direct | Group |
| --- | --- | --- |
| Host and path | chat host, `/api/message/undo` (command 11281) | group host, `/api/group/undomsg` (11192) |
| Parameters | `msgId`, `cliMsgIdUndo`, `clientId`, `toid` | `msgId`, `cliMsgIdUndo`, `clientId`, `grid`, `visibility`, `imei` |

`msgId` and `cliMsgIdUndo` are the target's server and client IDs. `clientId` is new for the request. The bridge sends `visibility` 0, as it does for group text. It needs both target IDs and otherwise sends nothing. It makes one attempt.

**Refusal.** A non-zero `error_code` or a negative `data.status` is a refusal. Code 211 means the recipient's Zalo version does not support recalls. The web client names no other code, including one for the time limit.

**Time limit.** The web client allows a recall for `settings.chat.time_undomsg` seconds, or 5 minutes without the setting. The server's limit is unknown. The bridge does not enforce one, because Zalo decides.

**Incoming.** A recall is an ordinary queue item with `msgType: "chat.undo"` and its own `msgId`. Its content is `{globalMsgId, cliMsgId, srcId, destId}`. The server ID decides the target. The client ID counts only for the same sender, and only while one side has no server ID. A usable `destId` replaces the conversation from the item's outer fields.

### Delete

`msgType: "chat.delete"` carries a list of `{uidFrom, uidTo, globalDelMsgId, clientDelMsgId, type, actionType, destId}`.

| Field | Meaning |
| --- | --- |
| The item's own `uidFrom` | The person who deleted |
| The entry's `uidFrom` | The author of the message |
| `type` | 1 or 3 is one message, 2 or 4 a whole conversation |
| `actionType` | 1 is a deletion for everyone, any other value one for this account only |

This is how the web client reads it. It rewrites a deletion for everyone locally to `chat.delete.everyone`. Nothing shows that the server sends that type.

The bridge handles only single messages. It applies a deletion for this account only when the item comes from this account, so a message that someone else deleted for themselves stays. Cleared conversations change nothing in Beeper.

One real `chat.delete` has arrived, in a group, for a message that the user deleted only for themselves. The bridge applied it correctly. A deletion for everyone by an admin has not been seen yet, so ignored items are written to the debug log with their `type` and `actionType`.

From Beeper, a bridge receives only an ordinary redaction. The Matrix event has no field for "only for me", and the bridge for X notes that Beeper handles that choice locally. The bridge therefore treats a redaction as a recall and does not advertise `delete_for_me`.

### Storage

Both kinds of item get the ID `recall:<msgId>` in `zalo_inbox`. The same transaction records the target in `zalo_recall` and deletes its `zalo_phone_history` row. `only_me` marks a deletion for this account, which never counts as a recall. Later copies from the socket, the snapshot or the phone are checked against `zalo_recall` and skipped.

A recall whose target is not in Beeper waits up to 30 minutes, in case a copy is already on its way, and then ends. Sync V2 recall records (types 36 and 33) are still skipped, because their target fields are not known.

## Polls

Polls exist only in groups. This section follows the web client's code and `ctdozlite`. Reading, voting and creating have worked in a real group.

### Events

A poll event is a group message with `msgType` `group.poll` and `content` `{action, href, thumb, title, description, params}`. `params` is an object or a JSON string with `pollId` and `question`, and also `msg`, `dName`, `uid`, `isAnonymous`, `pollVer` and `highLights`. `action` is `create`, `vote`, `update` (options were added), `share` or `close`. An event has no options or totals, so every client reads the poll itself.

`uidFrom` of a `vote` is the voter, also when the poll is anonymous. The parser therefore drops the person from every event except `create`, `share` and `close`, before anything is stored or logged.

The web client handles a control with `act_type` `poll` like the message. It has the group in `idTo` and the event in `content.content`. The bridge has not seen a real one, so a control only refreshes a poll that Beeper already shows.

### Requests

All requests use the `group_poll` host from the service map, or the group host if it is missing, with encrypted `params`.

| Request | Payload | Command |
| --- | --- | --- |
| `GET /api/poll/detail` | `poll_id`, `imei` | 12081 |
| `GET /api/poll/vote` | `poll_id`, `option_ids`, `imei` | 12084 |
| `POST /api/poll/create` | `group_id`, `question`, `options`, `expired_time`, `pinAct`, `allow_multi_choices`, `allow_add_new_option`, `is_hide_vote_preview`, `is_anonymous`, `poll_type`, `src`, `imei` | 12080 |

- `poll_id` and `option_ids` are numbers that can be larger than 2^53. `group_id` is a string without the `g`.
- `option_ids` is the whole new selection. An empty list withdraws the vote.
- `options` is a list of strings. `expired_time` 0 means no deadline. `src` 1 is the poll button next to the message box. `poll_type` is always 0.
- The create reply has `poll_id`, but no message ID is known. Error 166 means that the poll is closed or locked, and 161 on `create` means an invalid group.
- The limits are the web client's defaults: 2 to 30 options, 120 characters each, and 200 for the question. The server can send others, which the bridge does not read.

The detail has `question`, `creator`, `group_id`, `options[]` with `option_id`, `content`, `votes`, `voted` and `voters`, the `allow_*` and `is_*` settings, `joined`, `closed`, `expired_time` in milliseconds and `num_vote`. `is_hide_vote_preview` hides the results until `joined`, and the web client does not let such a vote be changed.

### Settings

| Field | Type | Meaning in the web client | From Beeper |
| --- | --- | --- | --- |
| `allow_multi_choices` | boolean | Any number of choices | The poll window |
| `is_anonymous` | boolean | Participants can't see any voters | `anonymous` |
| `is_hide_vote_preview` | boolean | Participants see the results only after they vote | `hide-results` |
| `allow_add_new_option` | boolean | Others may add options | `add-options` |
| `expired_time` | integer | Absolute time in milliseconds, 0 for none. The web client requires a future time. Zalo cuts it to the full minute, so the bridge rounds up | A duration |
| `pinAct` | boolean | Pin the poll. The web client also pins it with a second request | `pin`, second request only |

- The defaults of the bridge are false and 0. The web client starts with multiple choice and added options on.
- The web client and the Android app turn off `allow_add_new_option` when the results are hidden, so the bridge refuses the two together.
- Beeper's own option for hidden results is `undisclosed`: "Hide results until end of poll". Zalo has nothing with that meaning, because its results appear after each person's own vote. The bridge therefore does not offer Beeper's option (`poll_hidden_votes`) and refuses such a poll.
- The settings in the detail reply have the same names. The web client's own database allows `is_hide_vote_preview` to be empty, so the server may leave it out.

A pin uses the `group_board` host from the service map, or `https://groupboard-wpa.chat.zalo.me` for a session that was saved before the bridge kept it.

| Request | Payload | Command |
| --- | --- | --- |
| `GET /api/board/pin/list` | `groupId`, `boardVersion` 0, `imei` | 12001 |
| `GET /api/board/pinv2` | `grid` (the group without the `g`), `topicId` (the poll), `type` 3 | 12004 |

The list has `items[]` with `id` and `type`, and `pinLimit`. If the group has never had a pin, the list answers with error 265 instead, which the web client calls `UP_TO_DATE`: its version is still the 0 of the request. The web client counts the items itself before it pins. Error 166 means that this account may not pin. An older request, `/api/board/pin` (12144), takes the same payload. The web client chooses between them with a server setting that the bridge does not read. A pin worked in a real group on 24 December 2026, the first one there. A full list and error 166 have not been seen.

The web client also has `option/add` (12083), `share` (12085) and `end` (12089). The bridge does not use them.

### In Beeper

A poll is an `org.matrix.msc3381.poll.start` event. The results come from the poll results API instead of response events: votes can be anonymous or hidden, which events can't express, and one detail request has the exact totals. A poll with hidden results is `undisclosed`, and an edit makes it `disclosed` after this account votes. An added option is an edit too. When the poll is over, a `poll.end` event follows from the poll's creator.

An answer ID is `zalo-<option_id>`. Beeper chooses the IDs for a poll that it creates, so `zalo_poll` stores them with the `option_id` that has the same text. Options can be added or reordered without changing what an answer means.

The detail does not keep the order of the options: after votes, a real poll with three options came back as 1, 3, 2, probably with the most votes first. `zalo_poll` therefore stores the order that Beeper shows. New options go to the end, sorted by `option_id`, because those of a real poll rose in the order in which they were typed. This also keeps the order from revealing hidden results.

A vote is sent once. The bridge reads the poll before it, to reject a closed poll or an old option, and after it, because `error_code: 0` does not prove that the vote counts.

A new poll is recorded in `zalo_poll_send` as `uncertain` before the request, which is made once. A refusal or a failed connection removes the row. After a lost reply the row stays, and the same Matrix event never sends again. The settings from the command move from `zalo_poll_settings` into the row in the same transaction, and go back only after a refusal or a failed connection. The `create` event that comes back is matched by `poll_id`. If the reply was lost, it is matched only if exactly one attempt in the group within 5 minutes has the same question, options and type. The settings do not have to match, because Zalo may ignore one. If others may add options, there can be more options than were sent. The poll's message ID in Beeper is `<chat>/poll:<poll_id>`, and `zalo_message_alias` points Zalo's message ID to it.

A poll with settings is read again within seconds, because `error_code: 0` does not prove that they were taken over. The bridge then pins it, corrects how Beeper shows hidden results, and writes a notice in the chat if something differs. The list of pins is read before and after the pin. This continues after a restart.

Zalo sends no event when a deadline passes. `zalo_poll` keeps the deadline, and the bridge reads the poll once it is over and ends it in Beeper. It tries again, less and less often, for 7 days.

If the poll can't be read for 2 minutes, a text line replaces it. A later event tries again.

Phone history keeps polls as text. A poll that Beeper already shows is not imported again, because both use the same message ID. If a poll first appeared because of a later event, its original message can still be imported as a text line. A vote can also be imported as a line that names the voter, which the live path avoids.

## Call signals

The bridge announces an incoming call and does nothing else with it.

Evidence: the fields below are the ones that Zalo's web client, `ctdozlite` and `zalo-for-linux` agree on, unless noted. Real calls have confirmed some of them:

| Call | Seen |
| --- | --- |
| Direct video call, answered | The full signal arrives while the phone rings |
| Voice call, cancelled | Yes |
| Direct call, declined | Not seen yet |
| Group call | The alert has worked, and so have the receipts for a missed and an answered call. One declined call was seen, but the receipt made from it still has to be confirmed |

A call signal is an item in the control queue (commands 601 and 603) with `content.act_type: "voip"`. `content.act` names the event, and `content.data` is an object or a JSON string.

| | Direct call | Group call |
| --- | --- | --- |
| Starts to ring | `request` | `group_request` |
| Call ID | `callId` | `id` |
| Chat | `uidN`, the caller's user ID | `groupNoiseId`, taken to be the ID that messages use (no client explains it). `groupId` is a 32-bit ID and matched no chat in a real call. The bridge uses it only if `groupNoiseId` is missing |
| Caller | `uidN`; `uidFrom` is the same person's 32-bit ID | `hostCall`, a 32-bit ID. `partnerInfo[]` has the name |
| This account | `uidTo` | `receiverId` |
| Type | `params.extendData.callType` | `callType` (clients differ; the bridge follows `zalo-for-linux`) |
| Time | `ts` | `ts` |

`callType` 1 is video and 0 is voice. `params` and `extendData` can each be an object or a JSON string. For any other type the alert says only "Incoming call".

### When a call is over

- **Direct:** `cancel`, `end_call`, `reject`, `busy`, or `answer` with any status except 5. Status 5 is sent within a second of every incoming call and only means that a phone is ringing.
- **Group:** `group_cancel` or `group_end_call` with a `fromId` of 0, the host or this account, or `group_answer` with 0 or this account. From anyone else, it means that one member left or joined.

### When the bridge alerts

The ring must be at most 60 seconds old, which is the web client's limit. The call must not be over, and must not be this account's own. A ring without a time, a call ID or a valid chat gets no alert. A group that is not bridged yet gets no alert either.

A control cursor is not kept across restarts, so the server can replay old signals. The message ID is `<chat>/call-<call ID>`, which makes a replay of the same call a duplicate.

`ctdozlite` notes that some sessions get only a stub: `answer` with status 5 and no `extendData`. Nothing in a stub separates an incoming call from one that this account makes, so the bridge logs it and does not alert.

### Nothing is sent back

Clients that can take calls report "ringing" (407, or 12439 for a group). `ctdozlite` stopped doing that because it kept the user's phone from joining the call.

The bridge has no `/api/voicecall` request. Its socket writes pings, queue pulls and phone sync only, and a test checks that a call does not change them. It pulls the separate call queue (604) only if the server lists it.

### Group receipts

Zalo sent no log entry for four real group calls, although imported phone history has entries for older ones. The bridge therefore writes the receipt when the call ends for this account:

| Signal | Receipt | Evidence |
| --- | --- | --- |
| `group_cancel` or `group_end_call` from the host or 0 | Missed | The receipt has worked |
| `group_end_call` from this account with `reason` 1 | Answered | Seen in two calls that were answered on the phone |
| `group_end_call` from this account with `reason` 2 | Declined | Seen in one call that was declined on the phone |
| `group_answer` from this account with status 0 | Answered | In the bridge's code. Not recorded as seen |
| `group_answer` from this account with status 3 | Declined | Taken from `zalo-for-linux`, not seen yet |
| Any other signal that ends the call | The call, without an outcome | |

Real signals name the person in `fromId` or, in a `group_cancel`, only in `userId`. The end has no group ID or type, so the bridge remembers a ringing group call for 5 minutes. A restart during the ring can lose the receipt.

The message ID is `<chat>/call-log-<call ID>`, and the first outcome counts. The receipt has no duration, because no signal is known for this account leaving a call that others continue. A later phone sync could add the phone's own entry for the same call as a second line.

### Group caller

`hostCall` is a 32-bit ID, which matches no person in Beeper. The signal also has `mapNoiseId`, which no reference client reads. The bridge assumes that it links the 32-bit IDs to the user IDs that messages use, because `groupNoiseId` is the long ID of the group.

It accepts either direction, and only a result that is already a named person in Beeper and not this account. Then the alert and the receipt come from that person and read like the ones in a direct chat. Otherwise the bridge bot posts them with the name from `partnerInfo`.

It is still to be confirmed that group calls appear as the caller.

### Log entry of a direct call

For a direct call, the log entry arrives later as `chat.recommended` with `params` `{reason, isCaller, calltype, duration}`. It carries no call ID that is known, so it is not linked to the alert. A `recommened.misscall` was declined by this account if `isCaller` is 0 and `reason` is 3.

### Log lines

Few real calls have been seen, so the debug log records shapes:

| Line | Contents |
| --- | --- |
| `Zalo call signal` | The command, `act`, call ID, status and type codes, age and key names. If a ring gets no alert, the reason. `map_noise_id` is the form of `mapNoiseId`, without its IDs |
| `First Zalo control of this kind`, `First Zalo frame of this kind without controls` | Written once for anything else, in case a call arrives in another form |
| `Zalo control socket authenticated` | The queues that the server offers |

Names, user IDs, tokens, relay addresses and message content are not logged.

## Finding people

Evidence: `getUserByPhone` in the web client, and `ctdozlite`. The bridge has not looked up a real phone number yet.

| | |
| --- | --- |
| Request | Command 11420, `GET /api/friend/profile/get` on the friend service |
| Parameters | `phone`, `avatar_size` 240, `language`, `imei` |
| Phone number | Digits with the country code and without `+`. A leading `0` becomes `84` |
| Answer | `uid`, `display_name`, `zalo_name`, `avatar` |
| Error 216 | Nobody was found, or the person can't be found by phone number |
| Errors 312 and 313 | Too many lookups. The answer has the time when the limit ends in `expireTs` |

The bridge makes one attempt for each lookup, apart from trying the next address after an HTTP 404. A name is only searched for in the friend list, which comes from `getfriends` and is kept for 5 minutes. The web client can also look for a user name (`/api/friend/search/by-user-name`). The bridge does not use that, because its answer is not documented here.

Opening a chat makes no request to the other person. A Zalo direct chat needs no setup: its ID is the user ID of the other person.

## Locations

Evidence: the web client's code. `ctdozlite` reads the same fields and several other names for them. A real current position arrived on 24 December 2026. A place picked on the map has not been seen yet.

**Receiving.** The `msgType` is `chat.location.new`. `content` has `title` and `description`. `content.params` is a JSON string with `latitude`, `longitude`, `placeId`, `isUserLocation` and `srcId`. The web client itself builds a map link from the coordinates. The bridge does the same and ignores `href`. Without valid coordinates it writes a notice. Imported phone history shows a location as text, as before.

**Sending is not supported.** The web client can only forward an existing location through `/api/message/forward` or `/api/group/forward`, with `title`, `desc`, `appId`, `lat`, `lon` and `placeId`. A location from Beeper has no `placeId`, and no source shows what Zalo does without one. Beeper is told that locations can't be sent.

## Read receipts

Evidence: `sendSeen`, `sendSeenV2` and `sendGroupSeenV2` in the web client. `ctdozlite` uses the same endpoints with fewer fields. Zalo accepted a real receipt in a direct chat on 23 December 2026. In a group, "seen" showed on 24 December 2026.

| Chat | Command | Request |
| --- | --- | --- |
| Direct | 12118 | `POST /api/message/seenv2`, chat service |
| Group | 12124 | `POST /api/group/seenv2`, group service |

The encrypted parameters are `imei` and `msgInfos`. `msgInfos` is a JSON string with a list `data`, and with `senderId` (the other person) or `grid` (the group ID without `g`). The list names every message that was read, up to the newest 50:

| Field | Value |
| --- | --- |
| `cmi`, `gmi` | `cliMsgId` and `msgId` |
| `si`, `di` | `uidFrom` and `idTo`. In a direct chat `di` is `0`, in a group it is the bare group ID |
| `mt` | The `msgType` of the message, such as `webchat` |
| `st`, `at`, `cmd`, `ts` | The values that came with the message, or `-1` |

The web client makes one attempt, and does not try again after the errors 114 and -69.

The bridge saves these fields with each message from another person, but only while `network.send_read_receipts` or the chat's own `seen on` is on, or after `seen off all` or `seen on all` was used. It therefore sends nothing for older messages, for imported history, and for polls. A receipt covers the messages between the last read position and the new one. If there is no last position, it covers only the message that was read. A private read receipt in Beeper is not passed on.

Zalo treats "seen" as a position in the chat. In a direct chat on 24 December 2026, the bridge left out a message that was read while hidden and reported only the next one. Zalo then showed both as seen.

## Typing

Evidence: `sendIsTyping` and `_processRawMessages` in the web client, and `ctdozlite` for sending. Sending was reported working on 23 December 2026. Incoming signals were recognized in a direct chat on 24 December 2026. Both directions worked in a group on the same day.

| Chat | Command | Request | Parameters |
| --- | --- | --- | --- |
| Direct | 11144 | `POST /api/message/typing`, chat service | `toid`, `destType` 3, `imei` |
| Group | 11196 | `POST /api/group/typing`, group service | `grid`, `imei` |

The web client sends the signal at most every 10 seconds while someone types. There is no signal for the end. It shows a received signal for 10 seconds.

`destType` is `DEST_TYPING` in the web client: 3 for a person and 5 for an official account. `ctdozlite` sends 0, which does not match.

**Receiving.** The signal is in the list `actions` of a control frame. Real frames of command 602 have been seen, but their content was not logged. An action has `act_type` `typing`, and `act` `typing` or `gtyping`. Its `data` is a JSON object **without** the outer braces, with `uid`, `gid` for a group, `ts` in milliseconds and `isPC`. `ctdozlite` looks for the signal in `controls` instead, which does not match the web client. The bridge follows the web client. The action `fsending`, for a file that is being sent, is ignored.

## Attachments

**Downloads.** Files come from `dlfl.vn`, with redirects through `flchat.vn` to `dlmd.me`. Group videos can also go through numbered hosts on `mdchat.me`. These are anonymous HTTPS downloads and receive no session headers. Old history links on `dlfl.me` are not tried: the sampled files were all gone.

**Uploads.** Outgoing files are sent in parts of 1 MiB. A control message or the answer to the last part gives the address of the finished file. A separate request then delivers the message. Photos use the HD photo route.

**Captions.** The photo request has the field `desc`. The file request (`asyncfile/msg`) has no such field in the web client. A video has a `title`, which the bridge leaves empty: no source shows that Zalo displays a title that a client sends, and a video can still fall back to a file. The bridge sends these captions as a text instead.

**Video and voice.** They are sent as native Zalo video and voice when the format fits. Otherwise the original bytes go through the file route.

**Stickers.** Before it sends a native sticker, the bridge checks the sticker ID and the image against Zalo's catalog. For incoming stickers it prefers verified animated files, and turns PNG strips into GIFs.

The limits, formats and fallbacks are in [architecture](architecture.md#media).

Keep the bridge database private. Pending work can include message text, signed attachment links and Matrix file metadata. Confirmed delivery clears the queue contents. The history table keeps imported content.
