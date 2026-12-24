#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Ask Beeper's server what it does with a repeated transaction ID.

If the connection breaks after Beeper has stored a message, the bridge sends
it again with the same transaction ID. That prevents a double only if the
server returns the first event instead of storing a second one. This script
sends the same request twice and compares the answers.

It sends one notice as the other person into the test chat, and one event of
an unknown type as you, which no app shows. Nothing goes to Zalo. It is no
second bridge: it doesn't open the websocket, so the bridge can keep running.
It prints no token, name, room or event ID.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import secrets
import sqlite3
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from packaging.yamlsubset import YamlError, parse  # noqa: E402
from scripts.check_reliability import UsageError, find_chat, open_database  # noqa: E402

HIDDEN_TYPE = "com.github.mautrix_zalo.retry_check"
CODE = re.compile(r"[0-9a-f]{12}(-[0-9a-f]{8}){2}")


def read_config(path: str) -> tuple[str, str]:
    try:
        document = parse(Path(path).read_text(encoding="utf-8"))
        address, token = document["homeserver"]["address"], document["appservice"]["as_token"]
    except (OSError, YamlError, KeyError, TypeError):
        raise UsageError("the config can't be read") from None
    host = urllib.parse.urlsplit(str(address))
    if host.scheme != "https" and host.hostname != "127.0.0.1":
        raise UsageError("homeserver.address must start with https://")
    return str(address).rstrip("/"), str(token)


def find_users(db: sqlite3.Connection, chat: sqlite3.Row) -> tuple[str, str, str]:
    """Return the room, the other person's Matrix ID and your own."""
    where = (chat["bridge_id"], chat["id"], chat["receiver"])
    room = db.execute("SELECT mxid FROM portal WHERE bridge_id=? AND id=? AND receiver=?", where).fetchone()
    person = db.execute(
        "SELECT sender_mxid FROM message WHERE bridge_id=? AND room_id=? AND room_receiver=? AND sender_id<>room_receiver"
        " AND sender_mxid LIKE '@%' ORDER BY timestamp DESC LIMIT 1", where).fetchone()
    login = db.execute("SELECT user_mxid FROM user_login WHERE bridge_id=? AND id=?", (where[0], where[2])).fetchone()
    if not room or not person or not login:
        raise UsageError("the chat needs at least one message from the other person")
    return room[0], person[0], login[0]


def send(address: str, token: str, room: str, user: str, kind: str, txn: str, content: dict) -> str:
    path = "/".join(urllib.parse.quote(part, safe="") for part in ("rooms", room, "send", kind, txn))
    request = urllib.request.Request(
        f"{address}/_matrix/client/v3/{path}?{urllib.parse.urlencode({'user_id': user})}",
        data=json.dumps(content).encode(), method="PUT",
        headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            event = json.load(response).get("event_id")
    except urllib.error.HTTPError as error:
        error.close()
        raise UsageError(f"Beeper refused the request with status {error.code}") from None
    except (OSError, ValueError, AttributeError):
        raise UsageError("Beeper could not be reached") from None
    if not isinstance(event, str) or not event:
        raise UsageError("Beeper's answer has no event ID")
    return event


def mark(event: str) -> str:
    return hashlib.sha256(event.encode()).hexdigest()[:8]


def run(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Check whether Beeper recognizes a repeated transaction ID.")
    parser.add_argument("config", help="the bridge's config.yaml")
    parser.add_argument("database")
    parser.add_argument("--chat", required=True, help="the exact name of the test chat")
    parser.add_argument("--repeat", metavar="CODE", help="repeat an earlier check, with the code it printed")
    args = parser.parse_args(argv)
    if args.repeat and not CODE.fullmatch(args.repeat):
        raise UsageError("--repeat needs the code that an earlier check printed")

    address, token = read_config(args.config)
    db = open_database(args.database)
    try:
        room, person, own = find_users(db, find_chat(db, args.chat))
    finally:
        db.close()
    seed, *known = args.repeat.split("-") if args.repeat else [secrets.token_hex(6)]
    marks = []
    same = True
    for number, (title, user, kind) in enumerate((("the other person", person, "m.room.message"), ("you", own, HIDDEN_TYPE))):
        def ask(text: str) -> str:
            # In an encrypted room every attempt has other content, so this has too.
            return mark(send(address, token, room, user, kind, f"zalo_check_{seed}", {"msgtype": "m.notice", "body": text}))

        first = known[number] if known else ask("Retry check. This line should appear once.")
        again = ask("Retry check, second attempt. This line should not appear.")
        marks.append(first)
        same = same and first == again
        print(f"As {title}: " + ("the same event, no double" if first == again else "a NEW event, so a double"))
    print("\nRESULT: " + ("Beeper recognized the repeated requests" if same else "Beeper did not recognize a repeated request"))
    if same:
        print(f"Later, for example after an hour and after a day: --repeat {'-'.join([seed, *marks])}")
    return 0 if same else 1


def main() -> int:
    try:
        return run(sys.argv[1:])
    except UsageError as error:
        print(f"error: {error}", file=sys.stderr)
    except sqlite3.Error as error:
        print(f"error: the database can't be read ({type(error).__name__})", file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
