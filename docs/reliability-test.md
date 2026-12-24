# Reliability test

This test measures whether messages are lost, late or doubled when the bridge loses its connection or restarts. It was run once, with [these results](#results).

- [What you need](#what-you-need)
- [Labels](#labels)
- [Steps](#steps)
- [Check the result](#check-the-result)
- [What counts as a pass](#what-counts-as-a-pass)
- [Results](#results)
- [What the test can't show](#what-the-test-cant-show)
- [What the offline tests show](#what-the-offline-tests-show)

It takes about 40 minutes. The bridge is offline for about 5 minutes in total, at most 2 minutes at a time plus the time it needs to reconnect. For another 90 seconds it has no connection to Zalo. Your other Zalo chats reach Beeper late during these times.

## What you need

- **You:** your main account in Beeper and in the Zalo app on your phone.
- **The other person:** a second Zalo account, best in Zalo on a computer. Use a direct chat between the two accounts and nothing else in it during the test.
- **The operator:** someone with a terminal on the bridge's computer who can use `sudo`. The operator cuts the connection, restarts the bridge and runs the checker. With access to Beeper Desktop, and your permission, the operator can also send all messages marked **B**.

Before the test, the operator checks that no history import and no sign-in is running, that the bridge is connected, and that the realtime connection is on (`ZALO_CHAT_STREAM=1`). The operator copies `check_reliability.py` and `cut_network.sh` from `scripts/` to the bridge's data folder and runs all commands there.

The commands assume a user service called `mautrix-zalo-bridge`. For a system service, use `sudo systemctl` without `--user`.

## Labels

Every test message is only a label: the step, the sender and a number. The checker finds messages by these labels, because the database keeps a short preview of each text.

| Label | Sent from |
| --- | --- |
| `2b1`, `2b2`, … | **B:** Beeper, your main account |
| `2z1`, `2z2`, … | **Z:** Zalo, the other person |
| `2p1`, `2p2`, … | **P:** the Zalo app on your phone, your main account |
| `3b`, `3z` | The same text several times, without a number |

Send each label as its own message, in order and as fast as you can. If you make a mistake, carry on and write it down. To repeat a step, use a new number for it, such as 8 or 9.

## Steps

B and Z send at the same time. Wait 5 minutes after each step, so that late messages can arrive.

| Step | Bridge | B sends | Z sends | P sends |
| --- | --- | --- | --- | --- |
| 1 Baseline | Runs normally | `1b1` to `1b5` | `1z1` to `1z5` | `1p1`, `1p2` |
| 2 Cut | No network for 90 seconds, from the third message on | `2b1` to `2b10` | `2z1` to `2z10` | |
| 3 Same text | Still cut, right after step 2 | `3b` five times | `3z` five times | |
| 4 Restart | Restarts at about the fourth message | `4b1` to `4b10` | `4z1` to `4z10` | |
| 5 Same moment | Stopped for 2 minutes | | `5z1` to `5z5`, all at once | |
| 6 Sent while down | Still stopped | `6b1` to `6b5` | | `6p1` to `6p5` |
| 7 Upload | No connection to Zalo for 90 seconds, during the upload | the file `7b1.bin`, then `7b2` to `7b4` | | |

**Step 1.** Send the messages. The operator notes the time and runs the checker. Go on only if this step passes.

**Steps 2 and 3.** The operator starts this command when both sides have sent their third message. It cuts only the bridge, ends by itself, and prints how many packets it dropped. Do not restart the bridge during a cut, because the new process would not be cut.

```bash
sudo ./cut_network.sh 90 "$(systemctl --user show -p ControlGroup --value mautrix-zalo-bridge)"
```

If the command was killed and the cut stays, remove it:

```bash
sudo nft delete table inet zalo_cut
```

**Step 4.** Keep sending while the operator restarts the bridge:

```bash
systemctl --user restart mautrix-zalo-bridge
```

**Steps 5 and 6.** For messages in the same moment, the other person first writes `5z1` to `5z5` in another chat, for example with themselves. After the stop, they select all five and forward them to the test chat together. If their app can't do that, they send them quickly. The checker shows how many messages really share a millisecond.

```bash
systemctl --user stop mautrix-zalo-bridge
```

Start it again after 2 minutes:

```bash
systemctl --user start mautrix-zalo-bridge
```

**Step 7.** Make a file of 90 MB. If Beeper refuses it, use a smaller one.

```bash
head -c 90M /dev/urandom > 7b1.bin
```

Send the file without a caption, then the three texts. The operator repeats the checker with `--expect 7b=4`. When it says `still waiting` for `7b1`, the bridge is handling the file. The operator then cuts the connection to Zalo but keeps Beeper, whose host is in `homeserver.address` in `config.yaml`:

```bash
sudo ./cut_network.sh 90 "$(systemctl --user show -p ControlGroup --value mautrix-zalo-bridge)" matrix.beeper.com
```

If `7b1` was already bridged before the cut, the step showed nothing. Repeat it as step 8.

After the cut the upload starts from the beginning. At 0.5 MB per second, 90 MB take several minutes. The texts wait behind the file.

## Check the result

The checker opens the database read-only, and prints only labels, counts and times. Give it the exact name of the chat and the time of the first message. For one step:

```bash
python3 check_reliability.py sh-zalo.db --chat "NAME" --since 21:05 --log logs/bridge*.log --expect 2b=10 2z=10
```

For the whole test:

```bash
python3 check_reliability.py sh-zalo.db --chat "NAME" --since 21:05 --log logs/bridge*.log --expect 1b=5 1z=5 1p=2 2b=10 2z=10 3bx5 3zx5 4b=10 4z=10 5z=5 6b=5 6p=5 7b=4
```

`2b=10` means `2b1` to `2b10`. `3bx5` means five times `3b`.

The database shows what the bridge did, not what the apps show. So compare both apps at the end. Copy the chat from Beeper and from the other person's Zalo into two text files, and add `--seen beeper=beeper.txt --seen zalo=zalo.txt`. The checker reads only the labels in them. If an app does not let you copy, look through the chat for missing and doubled labels.

| Output | Meaning |
| --- | --- |
| `missing` | Lost, or it never reached the bridge. The sender's app shows whether it was sent |
| `still waiting` | Late: saved in `zalo_inbox` or `zalo_outbox`, and tried again. Check once more after 5 minutes |
| `unconfirmed` | Zalo never answered (`uncertain` in the outbox). The bridge doesn't send it again. Look in Zalo |
| `duplicated` | More copies than were sent |
| `out of order` | Arrived after a message with a higher number. From Zalo, this should happen only if Beeper kept refusing the message, its photo could not be loaded, or Zalo delivered it late |
| `slowest` | The longest delay. To Beeper it comes from the logs. To Zalo it is counted from when the bridge got the message |

The last line and the exit code say whether anything is lost, doubled or waiting. Remove the two scripts and `7b1.bin` afterwards.

## What counts as a pass

| Step | Pass |
| --- | --- |
| All | No label is missing or doubled, in the checker and in both apps. Nothing is waiting 5 minutes after the connection is back |
| 1 | No message took longer than 10 seconds, and none is out of order |
| 2, 3, 4 | An `unconfirmed` message is acceptable only if Beeper marked it as not delivered within 5 minutes after the connection was back. If it isn't in Zalo either, note it as a reported failure, not as a loss |
| 5 | The result counts for "same moment" only if the checker reports messages that share a millisecond |
| 6 | The messages from your phone appear in Beeper as your own |
| 7 | The file opens for the other person, has its full size, and comes before the three texts |

Write down the numbers of every step, also of the failed ones, and messages that are out of order. Order alone does not fail the test. Tick the item in the [roadmap](../ROADMAP.md) only with these results.

## Results

**24 December 2026**, commit `b4db8cf`, direct chat. The cut in steps 2 and 3 and the stop in steps 5 and 6 lasted 3 minutes instead of the planned times, because the second account was on a slow tablet.

| Step | Zalo to Beeper | Beeper to Zalo |
| --- | --- | --- |
| 1 Baseline | 7 of 7, at most 1 second | 5 of 5, at most 1 second |
| 2 Cut | 10 of 10 | 3 of 3 before the cut. 7 during the cut were marked as failed |
| 3 Same text | 5 of 5 | 5 during the cut were marked as failed |
| 4 Restart | 10 of 10, at most 20 seconds | 10 of 10 |
| 5 and 6 Stopped | 10 of 10 | 5 were marked as failed |
| 7 Upload | | 4 of 4. The cut came after 20 MB. The file arrived about 5 minutes after the connection was back, before the texts |

- **Nothing was lost without a notice, and nothing was doubled** in the bridge's database.
- **Beeper's server gives up on messages during a long outage.** All 17 messages from Beeper that were sent during the 3-minute outages got the status `m.bridge_unavailable`, "The bridge didn't respond in time", at the moment when the bridge reconnected. The bridge never received them. It made no difference whether the network was cut or the bridge was stopped. The messages sent during the short restart in step 4 arrived. The time limit is not known. One failed message was sent again with **Retry** and arrived once.
- **Not covered:** messages in the same millisecond, because the five messages of step 5 were sent about 5 seconds apart. The labels in the other person's Zalo were not compared one by one; only the file was looked up there.

## What the test can't show

- **Rare losses.** The test sends 81 messages. Even if none is lost, the real rate can still be about 1 in 25.
- **Doubles in Beeper from the database alone.** The bridge stores one row for each message, even if Beeper received it twice. Only a look at Beeper shows them.
- **Which of several identical texts is missing.** For step 3 there is only a count, and one loss together with one double looks correct.
- **Long outages.** Zalo keeps messages for a device that is away for a limited time. The limit is unknown.
- **Other kinds of messages**, groups, reactions, recalls, notifications and Beeper on other devices.

## What the offline tests show

The Go tests already cover these cases without a network:

| Case | Test |
| --- | --- |
| Bursts with the same text, time and client ID, and a replay after a restart | `TestBurstSameClientIDs`, `TestInboxResumesBurstAfterRestart` |
| A snapshot and a replay that contain the same messages, in the right order | `TestReconnectOrdersSnapshotAndReplayTogether`, `TestFirstSnapshotKeepsConcurrentMessages` |
| Beeper delivers the same event twice | `TestConcurrentTextRedelivery`, `TestOutboxBurstConcurrentRedelivery` |
| Zalo can't be reached, or its answer is lost | `TestTextOutboxRestartAndLostConfirmation` |
| An upload that breaks off at every stage | `TestMediaOutboxInterruptedTransfer`, `TestOutboxWorkerResumesAndMapsMedia` |
| A burst while Beeper can't be reached, with a restart and a replay | `TestIncomingBurstAcrossBeeperOutage` |
| Identical texts with lost answers, and one more from the Zalo app | `TestRepeatedTextWithLostConfirmations` |
| One message to Beeper fails. The later ones in the chat wait for it | `TestOrderAfterOneFailedBeeperSend`, `TestOrderInRealPortalQueue` |
| Beeper keeps refusing a message, or a photo can't be loaded. The chat goes on after a while | `TestRefusedMessageLetsChatContinue`, `TestBrokenPhotoLetsChatContinue` |
| Beeper is away for long. No message loses its place | `TestOutageKeepsOrder` |
| Beeper has a message, but its answer is lost. The next attempt repeats the transaction ID, also in encrypted rooms, for media and for your own messages | `TestLostBeeperReply`, `TestRetryRepeatsTransaction` |
| The bridge stops while it sends a text, a file or a caption to Zalo. Beeper is told once, and an echo corrects it | `TestSendInterruptedByRestart`, `TestInterruptedSendIsReportedOnce`, `TestInterruptedCaptionIsReportedOnce` |

These tests use invented servers. Two things depend on Beeper itself: what its server does with a repeated transaction ID, and how the apps show an unconfirmed message. The next two checks are for that.

### Check repeated requests to Beeper

If Beeper's answer to a message is lost, the bridge sends the message again with the same transaction ID. The Matrix specification says that the server then returns the first event. Beeper has not documented whether its server does, or for how long it remembers. If it doesn't, the message appears twice.

The script sends one request twice as the other person and twice as you, and compares the answers. You see one line in the test chat: "Retry check. This line should appear once." Nothing goes to Zalo, and the bridge can keep running. Run it in the repository folder on the bridge's computer, with the paths of the bridge's data folder:

```bash
python3 scripts/check_beeper_retry.py DATA/config.yaml DATA/sh-zalo.db --chat "NAME"
```

| Result | Meaning |
| --- | --- |
| `Beeper recognized the repeated requests` | A quick retry makes no double. Run the printed `--repeat` line after an hour, after a day and after a restart of the bridge, to see how long that holds |
| `Beeper did not recognize a repeated request` | A lost answer still leads to a double |

On 24 December 2026 Beeper recognized a request that was repeated at once, both ways. How long it remembers is not known yet.

Also look at the chat in Beeper: the line must be there once, and "second attempt" must not appear.

### Check an unconfirmed message in Beeper

The bridge has to stop while Zalo doesn't answer. Use only the test chat, and a step number that is still free, such as 8.

1. Cut the connection to Zalo but keep Beeper, with the command from step 7.
2. Send `8b1` from Beeper. Within 10 seconds, end the bridge without a clean stop:

   ```bash
   systemctl --user kill -s KILL mautrix-zalo-bridge
   ```

3. Start it again. The new process is not cut.

   ```bash
   systemctl --user start mautrix-zalo-bridge
   ```

4. Run the checker with `--expect 8b=1`. Go on only if it says `unconfirmed`. If not, repeat with a new number.
5. Wait 3 minutes, or 11 minutes if the realtime connection is off or fails. Beeper must show the message as not sent, with "Zalo delivery unconfirmed. Check the conversation before resending." The message must not be in Zalo.
6. Restart the bridge and wait again. Beeper must not report the message a second time.
7. Note what Beeper offers for this message on desktop and on the phone. If there is a **Retry**, use it once. Look in Zalo how many copies arrive.

On 24 December 2026, in a direct chat, Beeper first showed "Checking whether Zalo received this message". About 2.5 minutes after the bridge was started again, it showed the message as not sent, with the text above. The message was not in Zalo. Beeper offered no **Retry**, because the bridge reports the failure as final. Step 6 was not done.
