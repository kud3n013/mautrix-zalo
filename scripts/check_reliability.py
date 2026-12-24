#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Count lost, late and duplicated test messages in one chat.

docs/reliability-test.md explains the test. A test message is only a label:

    2b7    step 2, sent from Beeper, number 7
    2z7    step 2, sent by the other person in Zalo, number 7
    2p7    step 2, sent from your own Zalo app, number 7
    4z     step 4, one of several messages with the same text

The database is opened read-only. The output contains labels, counts and
times. It never contains other text, IDs, phone numbers or tokens.
"""

from __future__ import annotations

import argparse
import json
import re
import sqlite3
import sys
import unicodedata
from collections import Counter, defaultdict
from datetime import datetime, timedelta
from pathlib import Path

SENDERS = {"b": "Beeper to Zalo", "z": "Zalo to Beeper", "p": "own Zalo app to Beeper"}
LABEL = re.compile(r"(?:\[[^\]]*\]\s*)?([0-9][bzp])([0-9]{0,3})(?:\.[a-z0-9]{1,6})?", re.I)
IN_TEXT = re.compile(r"(?<![\w.-])([0-9][bzp])([0-9]{0,3})(?:\.[a-z0-9]{1,6})?(?![\w-])", re.I)
EXPECT = re.compile(r"([0-9][bzp])(=|x)([0-9]{1,3})", re.I)
SENT = "Sent message part to Matrix"
SEND_FAILED = "Failed to send message part to Matrix"
FAKE_MXID = "~fake:"


class UsageError(Exception):
    """A problem that can be shown without revealing anything."""


def label_of(text: object) -> tuple[str, int] | None:
    """Return (stream, number), with number 0 for a repeated text."""
    match = LABEL.fullmatch(text.strip()) if isinstance(text, str) else None
    return (match[1].lower(), int(match[2] or 0)) if match else None


def as_json(raw: object) -> dict:
    try:
        value = json.loads(raw) if isinstance(raw, (str, bytes)) else None
    except ValueError:
        value = None
    return value if isinstance(value, dict) else {}


def parse_time(raw: str) -> datetime:
    """Accept HH:MM[:SS] today, or a full local date and time."""
    try:
        if clock := re.fullmatch(r"(\d{1,2}):(\d{2})(?::(\d{2}))?", raw):
            hour, minute, second = (int(part or 0) for part in clock.groups())
            return datetime.now().replace(hour=hour, minute=minute, second=second, microsecond=0).astimezone()
        return datetime.fromisoformat(raw).astimezone()
    except ValueError:
        raise UsageError("times look like 21:05 or '2026-12-26 21:05'") from None


def parse_expect(items: list[str]) -> dict[str, tuple[int, bool]]:
    """Map a stream to its number of messages, and whether they are numbered."""
    out: dict[str, tuple[int, bool]] = {}
    for item in items:
        match = EXPECT.fullmatch(item)
        if not match or not int(match[3]) or match[1].lower() in out:
            raise UsageError("expect 2b=10 for 2b1 to 2b10, or 4zx10 for ten times 4z, each once")
        out[match[1].lower()] = (int(match[3]), match[2] == "=")
    return out


def open_database(path: str) -> sqlite3.Connection:
    file = Path(path)
    if not file.is_file():
        raise UsageError("the database file does not exist")
    db = sqlite3.connect(f"{file.resolve().as_uri()}?mode=ro", uri=True, timeout=5)
    db.execute("PRAGMA query_only=1")
    db.row_factory = sqlite3.Row
    return db


def find_chat(db: sqlite3.Connection, name: str) -> sqlite3.Row:
    def fold(value: object) -> str:
        return unicodedata.normalize("NFC", str(value or "")).strip().casefold()

    rows = db.execute(
        "SELECT p.bridge_id,p.id,p.receiver,p.name,g.name AS person FROM portal p"
        " LEFT JOIN ghost g ON g.bridge_id=p.bridge_id AND g.id=p.other_user_id WHERE p.mxid IS NOT NULL"
    )
    found = [row for row in rows if fold(name) and fold(name) in (fold(row["name"]), fold(row["person"]))]
    if len(found) != 1:
        raise UsageError(f"{len(found)} chats have exactly this name; one is needed")
    return found[0]


class Stream:
    """Everything known about the messages of one sender in one step."""

    def __init__(self) -> None:
        self.rows: list[dict] = []  # In Beeper and in Zalo, as far as the bridge knows.
        self.waiting: list[int] = []
        self.unconfirmed: list[int] = []


class Report:
    def __init__(self) -> None:
        self.streams: defaultdict[str, Stream] = defaultdict(Stream)
        self.unnamed: list[dict] = []  # Sent from Beeper; the text is no longer stored.
        self.inbox: Counter[str] = Counter()
        self.outbox: Counter[str] = Counter()
        self.unmapped = 0
        self.other = 0


def collect(db: sqlite3.Connection, chat: sqlite3.Row, since: datetime, until: datetime) -> Report:
    report = Report()
    start, end = int(since.timestamp() * 1000), int(until.timestamp() * 1000)
    where = (chat["receiver"], chat["id"], start, end)
    db.execute("BEGIN")  # One consistent view; the bridge keeps writing.
    jobs = {
        row["mxid"]: row
        for row in db.execute(
            "SELECT mxid,client_id,kind,body,state,ts FROM zalo_outbox"
            " WHERE login_id=? AND chat=? AND client_id BETWEEN ? AND ? ORDER BY client_id", where)
    }
    mapped = set()
    for row in db.execute(
        "SELECT m.rowid AS seq,m.id,m.mxid,m.timestamp/1000000 AS ts,m.sender_id,m.metadata,h.text FROM message m"
        " LEFT JOIN zalo_phone_history h ON h.login_id=m.room_receiver AND h.chat_id=m.room_id AND h.chat_id||'/'||h.msg_id=m.id"
        " WHERE m.bridge_id=? AND m.room_receiver=? AND m.room_id=? AND m.timestamp BETWEEN ? AND ? ORDER BY m.rowid",
        (chat["bridge_id"], chat["receiver"], chat["id"], start * 1_000_000, (end + 1) * 1_000_000 - 1),
    ):
        mapped.add(row["id"])
        if row["mxid"].startswith(FAKE_MXID):
            continue
        job = jobs.get(row["mxid"])
        entry = {"id": row["id"], "ts": row["ts"], "seq": row["seq"], "delay": None, "job": bool(job)}
        if job:
            entry["seq"] = job["client_id"]
            entry["delay"] = max(0, row["ts"] - job["client_id"]) / 1000
        label = label_of(as_json(row["metadata"]).get("preview")) or label_of(row["text"])
        own = row["sender_id"] == chat["receiver"]
        if label and (label[0][1] != "z") == own:
            report.streams[label[0]].rows.append(entry | {"number": label[1]})
        elif job:
            report.unnamed.append(entry)
        else:
            report.other += 1
    done = {entry["seq"] for stream in report.streams.values() for entry in stream.rows if entry["job"]}
    done |= {entry["seq"] for entry in report.unnamed}
    for job in jobs.values():
        report.outbox[job["state"]] += 1
        if job["client_id"] in done or job["state"] in ("rejected", "done") or job["mxid"].endswith("#caption"):
            continue
        if job["state"] == "accepted":  # In Zalo. The message row follows within seconds.
            report.unnamed.append({"id": "", "ts": job["ts"], "seq": job["client_id"], "delay": None, "job": True})
            continue
        content = as_json(job["body"])
        label = label_of(content.get("filename") or content.get("body") if content else job["body"])
        if label:
            stream = report.streams[label[0]]
            (stream.unconfirmed if job["state"] == "uncertain" else stream.waiting).append(label[1])
    now = datetime.now().timestamp()
    for row in db.execute(
        "SELECT mid,payload,retry FROM zalo_inbox WHERE login_id=? AND chat=? AND ts BETWEEN ? AND ?", where
    ):
        if not row["payload"]:
            report.inbox["done"] += 1
            report.unmapped += f"{chat['id']}/{row['mid']}" not in mapped
            continue
        report.inbox["due" if row["retry"] <= now else "waiting to retry"] += 1
        message = as_json(row["payload"])
        label = label_of(message.get("Text")) or label_of((message.get("Media") or {}).get("Title"))
        if label:
            report.streams[label[0]].waiting.append(label[1])
    db.execute("COMMIT")
    return report


def name_by_position(report: Report, expect: dict[str, tuple[int, bool]]) -> int:
    """Give the unnamed rows the missing labels, if exactly one fit exists.

    The outbox has one row for every Beeper event, so equal numbers mean that
    each missing message is one of these rows.
    """
    missing = []
    for name, (count, numbered) in sorted(expect.items()):
        if name[1] != "b":
            continue
        stream = report.streams[name]
        known = Counter(row["number"] for row in stream.rows)
        known.update(stream.waiting + stream.unconfirmed)
        if numbered:
            missing += [(name, n) for n in range(1, count + 1) if not known[n]]
        else:
            missing += [(name, 0)] * (count - known[0])
    if not missing or len(missing) != len(report.unnamed):
        return 0
    for (name, number), row in zip(missing, sorted(report.unnamed, key=lambda row: row["seq"])):
        report.streams[name].rows.append(row | {"number": number})
    report.unnamed.clear()
    return len(missing)


def read_logs(paths: list[str], chat: str, report: Report) -> int:
    """Add the delay of messages to Beeper, and count failed attempts."""
    rows = {row["id"]: row for name, stream in report.streams.items() if name[1] != "b" for row in stream.rows}
    failed = set()
    for path in paths:
        try:
            with open(path, encoding="utf-8", errors="replace") as file:
                for line in file:
                    if SENT not in line and SEND_FAILED not in line:
                        continue
                    entry = as_json(line)
                    row = rows.get(f"{chat}/{entry.get('message_id')}")
                    if entry.get("chat_id") != chat or row is None:
                        continue
                    if entry.get("message") == SEND_FAILED:
                        failed.add(row["id"])
                    elif entry.get("message") == SENT:
                        sent = datetime.fromisoformat(entry["time"]).timestamp()
                        row["delay"] = max(0.0, sent - row["ts"] / 1000)
        except (OSError, ValueError, KeyError):
            raise UsageError("a log file can't be read") from None
    return len(failed)


def compare(found: list[int], count: int, numbered: bool) -> tuple[list[int], list[int], int]:
    """Return the missing numbers, the extra copies, and how many came late in the order."""
    seen = Counter(found)
    if not numbered:
        return [0] * (count - seen[0]), [0] * (seen[0] - count), 0
    missing = [n for n in range(1, count + 1) if not seen[n]]
    extra = [n for n in sorted(seen) for _ in range(seen[n] - (1 <= n <= count))]
    highest = moved = 0
    for n in dict.fromkeys(found):
        moved += n < highest
        highest = max(highest, n)
    return missing, extra, moved


def names(stream: str, numbers: list[int]) -> str:
    counts = Counter(numbers)
    return " ".join(f"{stream}{n or ''}" + (f" ({k} times)" if k > 1 else "") for n, k in sorted(counts.items()))


def show(report: Report, expect: dict[str, tuple[int, bool]]) -> bool:
    clean = True
    for name, (count, numbered) in sorted(expect.items()):
        stream = report.streams[name]
        rows = sorted(stream.rows, key=lambda row: (row["ts"], row["seq"]) if name[1] == "b" else (row["seq"],))
        absent, extra, moved = compare([row["number"] for row in rows], count, numbered)
        waiting = list((Counter(stream.waiting) & Counter(absent)).elements())
        unconfirmed = list((Counter(stream.unconfirmed) & (Counter(absent) - Counter(waiting))).elements())
        missing = list((Counter(absent) - Counter(waiting) - Counter(unconfirmed)).elements())
        same = sum(n for n in Counter(row["ts"] for row in rows).values() if n > 1)
        delays = [row["delay"] for row in rows if row["delay"] is not None]
        print(f"{name}  {SENDERS[name[1]]}: expected {count}, bridged {count - len(absent)}")
        for title, numbers in (
            ("missing", missing), ("duplicated", extra), ("still waiting", waiting), ("unconfirmed", unconfirmed),
        ):
            if numbers:
                clean = False
                print(f"    {title}: {len(numbers)}  {names(name, numbers)}")
        if moved:
            print(f"    out of order: {moved}")
        if same:
            print(f"    sharing a millisecond: {same}")
        if delays:
            print(f"    slowest: {max(delays):.0f} s, median {sorted(delays)[len(delays) // 2]:.0f} s")
    return clean


def show_seen(source: str, expect: dict[str, tuple[int, bool]]) -> bool:
    """Compare the labels in a text copied from an app."""
    title, _, path = source.partition("=")
    try:
        text = Path(path).read_text(encoding="utf-8", errors="replace")
    except OSError:
        raise UsageError("a --seen file can't be read, use --seen beeper=FILE") from None
    if title not in ("beeper", "zalo"):
        raise UsageError("use --seen beeper=FILE or --seen zalo=FILE")
    found: defaultdict[str, list[int]] = defaultdict(list)
    for match in IN_TEXT.finditer(text):
        found[match[1].lower()].append(int(match[2] or 0))
    clean = True
    print(f"\nShown in {title}:")
    for name, (count, numbered) in sorted(expect.items()):
        numbers = [n for n in found[name] if bool(n) == numbered]
        missing, extra, moved = compare(numbers, count, numbered)
        clean = clean and not missing and not extra
        parts = [f"{count - len(missing)} of {count}"]
        parts += [f"missing {names(name, missing)}"] if missing else []
        parts += [f"duplicated {names(name, extra)}"] if extra else []
        parts += [f"out of order {moved}"] if moved else []
        print(f"  {name}: {', '.join(parts)}")
    return clean


def counts(values: Counter[str]) -> str:
    return ", ".join(f"{n} {state}" for state, n in sorted(values.items())) or "no rows"


def run(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Count lost, late and duplicated test messages in one chat.")
    parser.add_argument("database")
    parser.add_argument("--chat", required=True, help="the exact name of the test chat")
    parser.add_argument("--since", required=True, help="21:05 or '2026-12-26 21:05', local time")
    parser.add_argument("--until", help="the default is now")
    parser.add_argument("--expect", required=True, nargs="+", metavar="LABEL", help="2b=10 (2b1 to 2b10) or 4zx10 (4z ten times)")
    parser.add_argument("--log", nargs="+", default=[], metavar="FILE", help="bridge logs, for delays and failed attempts")
    parser.add_argument("--seen", action="append", default=[], metavar="APP=FILE", help="text copied from beeper or zalo")
    args = parser.parse_args(argv)

    expect = parse_expect(args.expect)
    since = parse_time(args.since)
    until = parse_time(args.until) if args.until else datetime.now().astimezone() + timedelta(minutes=1)
    if until <= since:
        raise UsageError("--until must be later than --since")
    db = open_database(args.database)
    try:
        chat = find_chat(db, args.chat)
        report = collect(db, chat, since, until)
    finally:
        db.close()
    guessed = name_by_position(report, expect)
    failed = read_logs(args.log, chat["id"], report) if args.log else 0

    print(f"Test messages from {since:%Y-%m-%d %H:%M:%S} to {until:%H:%M:%S}\n")
    clean = show(report, expect)
    unexpected = sum(len(stream.rows) for name, stream in report.streams.items() if name not in expect)
    print(f"\nInbox:  {counts(report.inbox)}")
    print(f"Outbox: {counts(report.outbox)}")
    notes = [
        (guessed, "from Beeper were sent later from the outbox. Their text is gone; they were matched by position."),
        (len(report.unnamed), "from Beeper have no stored text and fit no missing label. Compare the apps."),
        (report.unmapped, "inbox rows are done without a message in Beeper (reactions, recalls, or a loss)."),
        (failed, "failed at least once on the way to Beeper. Look for doubles in Beeper itself."),
        (unexpected, "test messages belong to steps that were not expected."),
        (report.other, "other messages are in this chat and time. They were not read further."),
    ]
    for number, text in notes:
        if number:
            print(f"Note: {number} {text}")
    clean = clean and not report.unnamed
    for source in args.seen:
        clean = show_seen(source, expect) and clean
    scope = "" if args.seen else " in the bridge's database"
    print("\nRESULT: " + (f"nothing lost, doubled or waiting{scope}" if clean else "look at the lines above"))
    return 0 if clean else 1


def main() -> int:
    try:
        return run(sys.argv[1:])
    except UsageError as error:
        print(f"error: {error}", file=sys.stderr)
    except sqlite3.Error as error:
        # SQLite can quote values in its messages.
        print(f"error: the database can't be read ({type(error).__name__})", file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
