# Zalo PC protocol notes

The connector uses Zalo PC HTTP and WebSocket services.

## Evidence used

- Official package redirect: <https://zalo.me/download/zalo-pc?utm=90000&client_type=mac&os_version=11>
- Downloaded artifact: `ZaloSetup-universal-26.12.10.dmg`
- The bundle is a universal Mach-O containing an x86_64 slice.
- SHA-256: `6ab12a334cbfd57830aad367343e4f066bfa0c35bebd20f0f853e7c54bb07112`
- Independent protocol reference: <https://github.com/ctdoteam1110/ctdozlite>
- Additional endpoint index: <https://github.com/vnuh05/ReZalo>

The Android Craft Anything study and ADB device checks provide comparison data. Runtime traffic uses the PC session. The group directory and session bootstrap have also been checked against a live account.

The current DMG's embedded configuration reports `apiVersion: 699` and `apiType: 30`; the connector uses those values. The package is version `26.12.10`.

## Desktop QR login contract

The actual desktop login path is QR-based:

1. `GET {auth}/api/login/reqqr` with the IMEI, computer name, language, client time, type, and client version.
2. Poll the returned `chk_wait_scan` URL until the phone scans the QR code.
3. Poll `chk_wait_cfirm` until the phone confirms the login. The response sets `zpw_sek`.
4. Call `getLoginInfo` with that cookie to receive the encrypted session metadata.

The bridge uses the native PC QR flow by default. The login request creates a QR ticket with the official PC endpoint, waits for the phone to scan and confirm it, captures the server-issued `zpw_sek`, and then calls `getLoginInfo` with the same device identity.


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

A successful response supplies `zpw_enk`, the numeric user id, display name, and a service map. `zpw_enk` is decoded into the AES key used for authenticated request payloads. The original `zpw_sek` remains both a cookie and an authentication header.

## Chat and history transport

`getfriends` and profile lookup populate direct contacts. The PC group directory uses `getlg/v4` followed by `getmg-v2` with zero versions for names and members. A group has a `g` prefix locally, and a bare `grid` on the wire. Direct texts use `sms` and group texts use `group/sendmsg`.

With `ZALO_CHAT_STREAM=1` the authenticated socket pulls advertised chat queues. A 533 missing-ID announcement triggers a 570 request. Each parsed page and its checkpoint commit together before fetching more. A rejected page leaves the previous checkpoint intact. HTTP `get-last-msgs` provides a baseline and periodic reconciliation. Read state from `get-last-seen` is best effort. Command 12009 requires a JSON-encoded `param` containing `group` and `oneone` lists of bare conversation IDs (up to 50 each). Replay retention and cursor expiry behavior still need live outage tests.

Sync V2 requires phone approval. Only completed transfers without warnings advance the per-chat incremental boundary. Unresolved senders and transfer limits are reported. Import and live messages share sender-scoped client/server ID aliases and media conversion. Ordinary bridgev2 backfill filters events inside an existing timeline. A missing mapping alone cannot prove a message was never delivered.

## Replies

Text that quotes a message uses `/api/message/quote` (command 11771) on the chat host and `/api/group/quote` (11197) on the group host. It adds `qmsgOwner`, `qmsgId`, `qmsgCliId`, `qmsgTs`, `qmsgType` and `qmsg` to the usual text parameters. The owner must be the sender's real user ID, `qmsgId` the server ID and `qmsgCliId` the sender's client ID. Zalo answers `error_code: 0` for wrong IDs too, and the phone then shows an ordinary message, so a successful response does not prove the quote worked. The bridge sends every quote as type 1 with a text preview.

An incoming item carries `quote` with `globalMsgId`, `cliMsgId` and `msg`. Sync V2 has the same data in the message metadata.

## Group members

`getmg-v2` lists a group's members in `memVerList` as `<uid>_<version>` strings, with `creatorId`, `adminIds`, `totalMember` and `setting` beside it. The web client and ctdozlite both read it this way. The bridge has no limit on the size of a group. WhatsApp's bridge, whose groups also reach about 1,000 people, has no limit by default either. Members are added 10 at a time and unknown profiles are loaded 50 at a time.

**Signals.** A change arrives as an item in the control queue, in the same list as the call signals, with `content.act_type: "group"`. This comes from the web client's code. The bridge has not seen a real one yet.

| `content.act` | Meaning |
| --- | --- |
| `join` | The people in `updateMembers` joined or were added |
| `leave`, `remove_member` | They left or were removed |
| `block_member` | They were blocked. The web client changes the member list only when `remove_member` arrives, so the bridge only checks the group |

`content.data` is an object or a JSON string with `groupId` (or `group_id`), `updateMembers` as a list of `{id, dName, avatar, type}`, `sourceId` for the person who did it, `totalMembers`, `version` and `time` in milliseconds. The bridge applies a signal that is at most 5 minutes old. An older one can be a replay, so it only starts a check. So does one that names this account.

**Check.** `getlg/v4` returns a version for every group. Each group signal carries the group's new version, and the web client loads only the groups whose version differs from its own. The bridge does the same a minute after it connects and then every 15 minutes, which is one request if nothing has changed. The versions inside `memVerList` belong to the people's profiles and are not used.

**Removal.** The bridge removes a person after a recent `leave` or `remove_member` that names them, or when a complete list does not have them. A list is complete only if all of these are true:

- It has exactly `totalMember` entries.
- This account is on it.
- `setting.lockViewMember`, which hides members from ordinary members, is off.

**Short lists.** After the first import of 69 groups, four lists were far too short: 2 of 110 members, 8 of 148, 2 of 604 and 4 of 992. The likely cause is a limit that Zalo offers for communities. According to [Zalo's help](https://help.zalo.me/huong-dan/chuyen-muc/tro-chuyen-nhom/quyen-xem-danh-sach-thanh-vien/), leaders can choose that ordinary members see only the leaders, can mention only them, and cannot see who joins or leaves. The web client reloads a group when `lockViewMember` changes, and adds a new admin itself if the group is locked and the list lacks them, so the server must be shortening the list. The log did not have the setting when these groups were loaded, so this is not confirmed for the four.

The bridge does not look for the hidden members in another way. Leaders and people who write are listed, and nobody is removed because of a short list.

`getgi/v2` (command 11162) returns members page by page in `currentMems` and `admins`, with `mpage`, `mcount` and `hasMoreMember`. The bridge does not use it. The web client asks for a next page only if the previous page had `hasMoreMember: 1`, never because `memVerList` is short. It has also retired that path: its defaults are `enable_flow_v2: true` and `drop_legacy_ginfo_api: 1`, and then `getmg-v2` is its only source.

A signal wins over a list that was requested up to a minute after it, and an older list never replaces a newer one. This account is never removed.

**Notices.** Zalo shows a line in the chat when someone joins, so Beeper shows one too if a recent signal names a single person. Departures are always silent: Zalo has a way to leave without telling the group, and no field is known that marks it.

The log line "Updated Zalo group members" gives the counts. `skipped` are people without a name, and `unlisted` is how many more members Zalo counts than it lists. `hidden` is `lockViewMember`, and `group_type` and `group_sub_type` are Zalo's own codes, whose meaning is not confirmed. Each check writes "Checked Zalo group members" with the number of groups whose list is `complete`, `hidden`, `short` without being hidden, or `missing`. "Zalo group member signal" has the act, age, counts and key names of each signal.

## Mentions

Beeper can mention only people who are in the Matrix room, so the room follows the group's member list (see [Group members](#group-members)).

Only group messages have mentions. This section follows the web client's code. No real one has been sent or received by the bridge yet.

A group text with mentions uses `/api/group/mention` (command 11198) on the group host, with `grid`, `message`, `clientId`, `mentionInfo`, `language` and `visibility`. It has no `imei`, unlike an ordinary group text. A quoting text stays on `/api/group/quote` and adds `mentionInfo`. That field is a JSON string holding a list of `{pos, len, uid, type}`:

- `pos` and `len` count UTF-16 code units, as JavaScript does. The range includes the `@`.
- `uid` is the user's real ID, with `type` 0. Everyone is `uid` "-1" with `type` 1, and the text in that range is `@All`.

The web client offers `@All` to group owners and admins, and to members of small groups. What the server does with one from anybody else is unknown. As with replies, `error_code: 0` does not prove that the mention worked. Photo and file captions can also carry `mentionInfo`; the bridge does not send it.

An incoming item carries the same list as `mentions`. When its content is an object, the offsets refer to `title`. The offsets come from the sender's client, so a range that is outside the text, splits an emoji or overlaps another range is ignored, and its text stays plain. Sync V2 has the same list in the message metadata, where user IDs can be global ones that must be resolved first.

In Beeper, a mentioned user becomes a link to that user. `m.mentions` names the people, and this account for `@All`. The bridge does not send a room mention for `@All`: this account is the only real user in the room, and naming it does not depend on the room's power levels. For the other direction, groups let every member mention the room, because Beeper hides `@room` otherwise. Imported history has links and an empty `m.mentions`.

The outbox stores the final text and its `mentionInfo` together, so a retry after a restart sends the same mention.

## Recalled and deleted messages

Recall and delete are separate actions in Zalo. A recall (thu hồi) removes a message for everyone and leaves a visible mark. A delete normally hides it only for the person who deleted it, without a mark, and everyone else keeps it.

| | Recall | Delete for me | Admin delete for everyone |
| --- | --- | --- | --- |
| Request | `/api/message/undo`, `/api/group/undomsg` | `/api/message/delete`, `/api/group/deletemsg` with `onlyMe: 1` | the same delete endpoints with `onlyMe: 0` |
| Incoming item | `chat.undo` | `chat.delete`, `actionType` not 1 | `chat.delete`, `actionType` 1 |
| In Beeper | removed, with the client's deleted marker | removed only for this account, without a marker | removed, with the client's deleted marker |
| Sent by the bridge | yes, for your own messages | never | never |

`onlyMe` and `actionType` have opposite meanings for the value 1. The bridge never calls a delete endpoint, and a refused recall does not fall back to one: `onlyMe: 1` would hide the message here while the recipient keeps it.

### Recall

These shapes come from the current Zalo web client. A second client implementation uses the same requests, and also sends `imei` in direct chats.

| | Direct | Group |
| --- | --- | --- |
| Host and path | chat host, `/api/message/undo` (command 11281) | group host, `/api/group/undomsg` (11192) |
| Parameters | `msgId`, `cliMsgIdUndo`, `clientId`, `toid` | `msgId`, `cliMsgIdUndo`, `clientId`, `grid`, `visibility`, `imei` |

`msgId` and `cliMsgIdUndo` are the target's server and client IDs. `clientId` is new for the request. The bridge sends `visibility` 0, as it does for group text. It needs both target IDs and otherwise sends nothing. It makes one attempt.

A non-zero `error_code` or a negative `data.status` is a refusal. Code 211 means the recipient's Zalo version does not support recalls. The web client names no other code, including one for the time limit. That client allows a recall for `settings.chat.time_undomsg` seconds, or 5 minutes without the setting. The bridge does not enforce a limit, because Zalo decides. As with replies, `error_code: 0` does not prove that the recall worked.

An incoming recall is an ordinary queue item with `msgType: "chat.undo"` and its own `msgId`. Its content is `{globalMsgId, cliMsgId, srcId, destId}`. The server ID decides the target. The client ID counts only for the same sender, and only while one side has no server ID. A usable `destId` replaces the conversation from the item's outer fields.

### Delete

`msgType: "chat.delete"` carries a list of `{uidFrom, uidTo, globalDelMsgId, clientDelMsgId, type, actionType, destId}`. The item's own `uidFrom` is the person who deleted, and the entry's `uidFrom` is the author. `type` 1 or 3 is one message, 2 or 4 a whole conversation. The web client treats `actionType` 1 as a deletion for everyone and any other value as one for this account only. It rewrites the first kind locally to `chat.delete.everyone`; nothing shows that the server sends that type.

The bridge handles only single messages. It applies a deletion for this account only when the item comes from this account, so a message that someone else deleted for themselves stays. Cleared conversations change nothing in Beeper. One real `chat.delete` has arrived, in a group, for a message that the user deleted only for themselves, and the bridge applied it correctly. A deletion for everyone by an admin has not been seen yet, so ignored items are written to the debug log with their `type` and `actionType`.

From Beeper, a bridge receives only an ordinary redaction. The Matrix event has no field for "only for me", and the bridge for X notes that Beeper handles that choice locally. The bridge therefore treats a redaction as a recall and does not advertise `delete_for_me`.

### Storage

Both kinds of item get the ID `recall:<msgId>` in `zalo_inbox`. The same transaction records the target in `zalo_recall` and deletes its `zalo_phone_history` row. `only_me` marks a deletion for this account, which never counts as a recall. Later copies from the socket, the snapshot or the phone are checked against `zalo_recall` and skipped. A recall whose target is not in Beeper waits up to 30 minutes, in case a copy is already on its way, and then ends. Sync V2 recall records (types 36 and 33) are still skipped, because their target fields are not known.

## Polls

Polls exist only in groups. This section follows the web client's code and `ctdozlite`. The live log has two real poll messages. The bridge has not sent a poll request yet.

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
- `options` is a list of strings. `expired_time` 0 means no deadline. `src` 1 is the poll button next to the message box. The bridge sends the web client's defaults for the rest, except `allow_add_new_option`, which is false because Beeper does not offer it.
- The create reply has `poll_id`, but no message ID is known. Error 166 means that the poll is closed or locked, and 161 on `create` means an invalid group.
- The limits are the web client's defaults: 2 to 30 options, 120 characters each, and 200 for the question. The server can send others, which the bridge does not read.

The detail has `question`, `creator`, `group_id`, `options[]` with `option_id`, `content`, `votes`, `voted` and `voters`, the `allow_*` and `is_*` settings, `joined`, `closed`, `expired_time` in milliseconds and `num_vote`. `is_hide_vote_preview` hides the results until `joined`, and the web client does not let such a vote be changed.

The web client also has `option/add` (12083), `share` (12085) and `end` (12089). The bridge does not use them.

### In Beeper

A poll is an `org.matrix.msc3381.poll.start` event. The results come from the poll results API instead of response events: votes can be anonymous or hidden, which events can't express, and one detail request has the exact totals. A poll with hidden results is `undisclosed`, and an edit makes it `disclosed` after this account votes. An added option is an edit too. When the poll is over, a `poll.end` event follows from the poll's creator.

An answer ID is `zalo-<option_id>`. Beeper chooses the IDs for a poll that it creates, so `zalo_poll` stores them with the `option_id` that has the same text. Options can be added or reordered without changing what an answer means.

A vote is sent once. The bridge reads the poll before it, to reject a closed poll or an old option, and after it, because `error_code: 0` does not prove that the vote counts.

A new poll is recorded in `zalo_poll_send` as `uncertain` before the request, which is made once. A refusal or a failed connection removes the row. After a lost reply the row stays, and the same Matrix event never sends again. The `create` event that comes back is matched by `poll_id`. If the reply was lost, it is matched only if exactly one attempt in the group within 5 minutes has the same question, options and type. The poll's message ID in Beeper is `<chat>/poll:<poll_id>`, and `zalo_message_alias` points Zalo's message ID to it.

If the poll can't be read for 2 minutes, a text line replaces it. A later event tries again.

Phone history keeps polls as text. A poll that Beeper already shows is not imported again, because both use the same message ID. If a poll first appeared because of a later event, its original message can still be imported as a text line. A vote can also be imported as a line that names the voter, which the live path avoids.

## Call signals

The bridge announces an incoming call and does nothing else with it. No real call has been seen by the bridge yet. The fields below are the ones that Zalo's web client, `ctdozlite` and `zalo-for-linux` agree on, unless noted.

A call signal is an item in the control queue (commands 601 and 603) with `content.act_type: "voip"`. `content.act` names the event, and `content.data` is an object or a JSON string.

| | Direct call | Group call |
| --- | --- | --- |
| Starts to ring | `request` | `group_request` |
| Call ID | `callId` | `id` |
| Chat | `uidN`, the caller's user ID | `groupNoiseId`, taken to be the ID that messages use (no client explains it). `groupId` is a 32-bit ID and matched no chat in a real call |
| Caller | `uidN`; `uidFrom` is the same person's 32-bit ID | `hostCall`, a 32-bit ID. `partnerInfo[]` has the name |
| This account | `uidTo` | `receiverId` |
| Type | `params.extendData.callType` | `callType` (clients differ; the bridge follows `zalo-for-linux`) |
| Time | `ts` | `ts` |

`callType` 1 is video and 0 is voice. `params` and `extendData` can each be an object or a JSON string. For any other type the alert says only "Incoming call".

A call is over after:

- **Direct:** `cancel`, `end_call`, `reject`, `busy`, or `answer` with any status except 5. Status 5 is sent within a second of every incoming call and only means that a phone is ringing.
- **Group:** `group_cancel` or `group_end_call` with a `fromId` of 0, the host or this account, or `group_answer` with 0 or this account. From anyone else, it means that one member left or joined.

The bridge alerts when the ring is at most 60 seconds old, which is the web client's limit, and the call is not over or its own. A ring without a time, a call ID or a valid chat gets no alert. A control cursor is not kept across restarts, so the server can replay old signals. The message ID is `<chat>/call-<call ID>`, which makes a replay of the same call a duplicate.

**Unsupported.** `ctdozlite` notes that some sessions get only a stub: `answer` with status 5 and no `extendData`. Nothing in a stub separates an incoming call from one that this account makes, so the bridge logs it and does not alert. A group that is not bridged yet gets no alert either.

**Nothing is sent back.** Clients that can take calls report "ringing" (407, or 12439 for a group). `ctdozlite` stopped doing that because it kept the user's phone from joining the call. The bridge has no `/api/voicecall` request. Its socket writes pings, queue pulls and phone sync only, and a test checks that a call does not change them. It pulls the separate call queue (604) only if the server lists it.

Because no real call has been seen, the debug log records shapes. `Zalo call signal` has the command, `act`, call ID, status and type codes, age, key names and, if a ring gets no alert, the reason. `First Zalo control of this kind` and `First Zalo frame of this kind without controls` appear once for anything else, in case a call arrives in another form. `Zalo control socket authenticated` lists the queues that the server offers. Names, user IDs, tokens, relay addresses and message content are not logged.

**Group receipts.** Zalo sent no log entry for four real group calls, although imported phone history has entries for older ones. The bridge therefore writes the receipt when the call ends for this account:

| Signal | Receipt |
| --- | --- |
| `group_cancel` or `group_end_call` from the host or 0 | Missed |
| `group_end_call` from this account with `reason` 1 | Answered. Seen in two calls that were answered on the phone |
| `group_end_call` from this account with `reason` 2 | Declined. Seen in one call that was declined on the phone |
| `group_answer` from this account with status 3 | Declined. Taken from `zalo-for-linux`, not seen yet |
| Anything else from this account | The call, without an outcome |

**Group caller.** `hostCall` is a 32-bit ID, which matches no person in Beeper. The signal also has `mapNoiseId`, which no reference client reads. The bridge assumes that it links the 32-bit IDs to the user IDs that messages use, because `groupNoiseId` is the long ID of the group. It accepts either direction, and only a result that is already a named person in Beeper and not this account. Then the alert and the receipt come from that person and read like the ones in a direct chat. Otherwise the bridge bot posts them with the name from `partnerInfo`. The debug log has the form of the map as `map_noise_id`, without its IDs.

Real signals name the person in `fromId` or, in a `group_cancel`, only in `userId`. The end has no group ID or type, so the bridge remembers a ringing group call for 5 minutes. A restart during the ring can lose the receipt. The ID is `<chat>/call-log-<call ID>`, and the first outcome counts. The receipt has no duration, because no signal is known for this account leaving a call that others continue. A later phone sync could add the phone's own entry for the same call as a second line.

For a direct call, the log entry arrives later as `chat.recommended` with `params` `{reason, isCaller, calltype, duration}`. It carries no call ID that is known, so it is not linked to the alert. A `recommened.misscall` was declined by this account if `isCaller` is 0 and `reason` is 3.

## Attachments

Files can use dlfl.vn and redirects through flchat.vn to dlmd.me for anonymous HTTPS downloads. It receives no session headers. Outgoing files use 256000-byte chunks, file completion controls and a separate delivery request. Photos use the HD photo route. Voice and video keep their original bytes via the file route. The bridge checks sticker IDs against the catalog and image content before sending natively. Incoming stickers prefer verified animated assets and skip sprite sheets. Remaining fallbacks and test commands are listed in the README.

Keep the bridge database private. Pending work may include message bodies, signed attachment links and Matrix file metadata. Confirmed delivery clears queue payloads. The history table retains imported content.
