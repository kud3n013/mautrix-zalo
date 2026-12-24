# Roadmap

What the bridge still needs, in priority order. The [README](README.md) describes what works today.

An item is done when it passes the checks in the [development guide](docs/development.md) and has been confirmed in both Zalo and Beeper. Update its status here in the same commit.

**Evidence** says how much is known about the Zalo side:

- **Known:** Zalo's web client or another working client implements it, or the bridge already handles the data. It still needs a live check.
- **Partial:** the endpoint or message type is known, but not the full request or response.

## 1. Reliability

- [ ] Measure lost and duplicate messages in both directions across a disconnect and restart, including repeated text, matching timestamps and interrupted uploads. The test was run on 24 December 2026 with [these results](docs/reliability-test.md#results): nothing was doubled or lost without a notice, but Beeper marks messages as failed that you send during an outage of about 3 minutes. Still open: matching timestamps, and comparing all labels in the other person's Zalo.
- [ ] Check with `scripts/check_beeper_retry.py` whether Beeper recognizes a repeated request, and how its apps show an unconfirmed message. On 24 December 2026 Beeper recognized a request that was repeated at once, as the other person and as you. An unconfirmed message was checked on the same day: after a hard stop in the middle of sending, Beeper reported it as not sent, without a **Retry**. Still open: how long Beeper remembers a repeated request, and that a second restart does not report the same message again.
- [ ] Take inventory of old attachments that arrived as notices. Separate expired links from failures that can be retried, then repair the recoverable ones.
- [ ] Check imported history in Beeper on mobile.
- [ ] Confirm incoming group photos, files and voice notes.

## 2. Everyday messaging

| Status | Feature | Direction | Evidence | Notes |
| --- | --- | --- | --- | --- |
| Needs live check | Reactions | Both | Known | Built for Zalo's six default emoji: add and remove, with several different ones per person. Zalo accepted and echoed both from Beeper, in a direct chat and a group. Another person's reaction in a group appears in Beeper and goes away when they remove it. Still to confirm: how reactions from Beeper look in the Zalo app. Zalo's wider reaction set is not supported. |
| Done | Quoted replies | Both | Known | Built for direct and group chats, and for history from the next phone transfer. Only a text message can quote from Beeper. Confirmed in both directions in a group. A reply from Beeper in a direct chat, which uses another endpoint, was reported working on 24 December 2026. History imported by earlier builds has no quotes. |
| Needs live check | Recalled messages | Zalo to Beeper | Known | Built for direct and group chats. Confirmed in a group for your own messages recalled in Zalo, and for a message you delete only for yourself. The original is not imported from phone history later. A recall by the other person in a direct chat was confirmed on 24 December 2026. Still to confirm: a recall by someone else in a group, and a removal by a group admin. |
| Needs live check | Recall own message | Beeper to Zalo | Known | Confirmed in a group, and reported working in a direct chat on 24 December 2026. A refusal is reported in the chat. Still to confirm: the notice when Zalo refuses an old message. The time limit is set by the server and still unknown; the web client falls back to 5 minutes. |
| Needs live check | Message deleted only for me | Zalo to Beeper | Known | Built for single messages in direct and group chats, following the web client's code. Confirmed for one message in a group. It removes only your copy. Still to confirm: a direct chat. Cleared chats are ignored. |
| Needs live check | Mentions | Both | Known | Built for group texts and text replies, and for history from the next phone transfer. Mentions in photo captions from Beeper are sent as plain text. Mentions from Beeper were reported working in a test group on 22 December 2026, after the group's members had been added to the room (see the next row). In Beeper Desktop, `@room` is offered only after typing `@r`. Still to confirm: a mention of you that comes from Zalo, and one in a text reply. Zalo's answer to `@All` without permission is unknown. History that is already in Beeper is not changed. |
| Needs live check | Group members | Zalo to Beeper | Known | The import works: its first version added 1,245 people to 69 groups. Four groups with 110 to 992 members list only 2 to 8 people, because their leaders hide the list (`hidden` in the log). The other 66 groups count as `complete`, and nobody was removed by mistake. The largest full list seen had 64 members, so a really large group is still untested. It now covers whole groups, and follows people who join and leave through control signals, with a check of the group versions every 15 minutes. A real join signal was seen and applied on 23 December 2026. Still to confirm: one person leaving. If any group counts as `short` in the log line "Checked Zalo group members", look for another cause. |
| Needs live check | Call notifications | Zalo to Beeper | Known | Built for voice and video calls, direct and in groups that are already bridged. The signal and its fields come from Zalo's web client and two other clients. Confirmed with a direct video call that was answered: the full signal arrives while the phone rings. The alert is plain text, because Beeper's call button can't open Zalo. A cancelled voice call was seen too. Group calls were skipped at first because `groupId` is a 32-bit ID; the bridge now uses `groupNoiseId`, which no reference client explains, and alerts only if it matches a bridged group. The group alert has worked. Zalo sent no log entry for four group calls, so the bridge writes the receipt from the signal that ends the call. Missed and answered group receipts have worked. Still to confirm: that group messages appear as the caller, which relies on the undocumented `mapNoiseId`, the declined group receipt (`reason` 2, seen in one real call), and a declined direct call. Search the log for `Zalo call signal` after a test call. |
| Needs live check | Read receipts | Beeper to Zalo | Known | Built for direct and group chats, from the web client's code. Off by default, because others can see it. Turn it on with `network.send_read_receipts`. Reported working on 23 December 2026, and the log shows a direct chat where Zalo accepted the receipt. Still to confirm: a group, and that the unread count on your phone goes away. |
| Needs live check | Hide seen and typing in one chat | Beeper to Zalo | Known | Built as the bot command `seen on`, `seen off` or `seen reset`, with a chat's name or inside the chat. Confirmed in a direct chat on 24 December 2026: `seen off`, `seen reset`, and `seen on` as the exception while all other chats are hidden, which shows "seen" but not typing. Still to confirm: a group, whether a hidden chat stays unread on your phone, whether a reply alone makes Zalo show "seen", and whether a phone keyboard changes `!zalo`. |
| Needs live check | Hide seen and typing in all chats | Beeper to Zalo | Known | Built as `seen off all` and `seen on all` in the bot's chat. A chat's own setting wins. Confirmed in a direct chat on 24 December 2026: both commands work at once, for "seen" and for typing. A message read while hidden stayed without "seen" until a newer one was read with "seen" on. The bridge reported only the newer one, but Zalo then showed both as seen. Still to confirm: that the choice holds after a restart, and a group. If `network.send_read_receipts` is off, also that Beeper still sends receipts to the bridge after `seen on all`. |
| Needs live check | Captions on videos and files | Beeper to Zalo | Known | Zalo's file request has no caption, so the text follows the file as its own message. It is sent only after Zalo has accepted the file, and survives a restart. Deleting the message in Beeper recalls both. Confirmed with a file in a direct chat on 24 December 2026: the order, one copy on each side, and the recall. Still to confirm: a video, and a group. |
| Needs live check | Location messages | Zalo to Beeper | Known | Built for direct and group chats from the web client's code. Beeper gets a Matrix location, with a map link in the text. A current position, sent from the own Zalo app, arrived as a location on 24 December 2026. Still to confirm: a place picked on the map, one from another person, and how it looks in Beeper on desktop and mobile. Live locations are not covered. |
| Needs live check | Start a direct chat | Beeper to Zalo | Known | Built for friends, by name or ID, and for phone numbers, from the web client's code. It sends no message and no friend request. Beeper found friends by name on 24 December 2026, and opened the existing chat. Still to confirm: a lookup by phone number, that a first message arrives in a new chat, and what Zalo answers when a stranger does not accept messages. |
| Needs live check | Typing | Both | Known | Built from the web client's code, for direct and group chats. Sending is off by default, because others can see it. Turn it on with `network.send_typing`. Typing from Zalo needs the realtime connection. Sending was reported working on 23 December 2026. Typing from Zalo was confirmed in a direct chat on 24 December 2026. Still to confirm: groups in both directions. |

## 3. Polls

Polls belong to group chats. Synced history shows them as text. All three parts are built from the code of Zalo's web client and `ctdozlite`. They were first used with a real group on 23 December 2026.

| Status | Feature | Direction | Evidence | Notes |
| --- | --- | --- | --- | --- |
| Needs live check | Show polls and results | Zalo to Beeper | Known | A real poll appeared in Beeper, and Beeper asks the bridge for the results. Zalo returned the options in another order after votes, which also moved them in Beeper. The bridge now keeps the order; this fix still needs a live check. Still to confirm: an added option, a closed poll, an anonymous poll, a poll with hidden results, and Beeper on mobile. On 24 December 2026, a poll that was believed to hide its results arrived without that setting. The web client reads the same field, so the bridge now writes only the settings of each new poll to the log (`Zalo poll settings`) to find out. |
| Done | Vote | Beeper to Zalo | Known | Confirmed in a real group, in a poll from Zalo and in one from Beeper. The bridge reads the poll again to check each vote. Withdrawing a vote was reported working on 24 December 2026. |
| Done | Create a poll | Beeper to Zalo | Known | Confirmed in a real group with a multiple-choice poll. It was created once, appeared once in Beeper, and voting in it worked. |
| Needs live check | Poll settings | Beeper to Zalo | Known | `!zalo poll` in a group chooses the settings for the next poll from Beeper: anonymous, results hidden until you vote, others may add options, a deadline, and a pin. The fields come from the web client's code. The bridge reads the poll back and reports a setting that Zalo did not take over. When a deadline passes, the poll ends in Beeper. Still to confirm: each setting in a real group, the pin request, and how the poll looks in Beeper. |
| Open | Close a poll, add an option | Beeper to Zalo | Known | The Zalo requests are known. The bridge framework does not pass on the end of a poll, and Beeper has no way to add an option. |

## 4. Later

- [ ] Send a location from Beeper. Partial evidence: the web client can only forward a location that already exists, together with its `placeId`. No source shows a request for a new one.
- [ ] More than one Zalo login.

## Not planned

- **Call audio and video.** The bridge announces a call and shows its log entry. You answer in the Zalo app.
- **Delete only for me, from Beeper to Zalo.** A bridge receives the same event as for deleting for everyone, so it cannot tell the two apart. Deleting in Beeper through the bridge means recall.
- **End-to-end encrypted Zalo chats.**
- **Editing and threads.** No Zalo equivalent has been identified. Beeper is told they are unavailable.
- **Stickers in Beeper's own picker.** Beeper controls the picker.
