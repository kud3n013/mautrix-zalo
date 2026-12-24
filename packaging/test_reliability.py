# SPDX-License-Identifier: Apache-2.0
"""The reliability checker, on synthetic databases only."""

from __future__ import annotations

import contextlib
import io
import json
import re
import sqlite3
import subprocess
import tempfile
import unittest
from datetime import datetime, timedelta
from pathlib import Path

from scripts import check_reliability

ROOT = Path(__file__).resolve().parents[1]
START = datetime(2026, 1, 2, 21, 0).astimezone()
BASE = int(START.timestamp() * 1000)
SELF, PEER = "900900900", "800800800"
SECRET = "private words"

# The columns of the framework tables that the checker reads.
FRAMEWORK = """
CREATE TABLE portal (bridge_id TEXT, id TEXT, receiver TEXT, mxid TEXT, other_user_id TEXT, name TEXT);
CREATE TABLE ghost (bridge_id TEXT, id TEXT, name TEXT);
CREATE TABLE message (rowid INTEGER PRIMARY KEY, bridge_id TEXT, id TEXT, mxid TEXT, room_id TEXT,
 room_receiver TEXT, sender_id TEXT, timestamp BIGINT, metadata TEXT);
"""


def connector_schema() -> str:
    """Take the bridge's own tables from its source, so the two can't drift apart."""
    source = "".join((ROOT / "pkg/connector" / name).read_text(encoding="utf-8") for name in ("delivery.go", "outbox.go", "historystore.go"))
    tables = [re.search(rf'CREATE TABLE IF NOT EXISTS {name} [^"`]*', source) for name in ("zalo_inbox", "zalo_outbox", "zalo_phone_history")]
    return ";".join(match[0] for match in tables if match)


class CheckerTests(unittest.TestCase):
    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.path = self.folder / "bridge.db"
        self.db = sqlite3.connect(self.path)
        self.addCleanup(self.db.close)
        self.db.executescript(FRAMEWORK + connector_schema())
        self.db.execute("INSERT INTO portal VALUES ('b',?,?,'!r',?,'')", (PEER, SELF, PEER))
        self.db.execute("INSERT INTO ghost VALUES ('b',?,'Test chat')", (PEER,))
        self.next = 0

    def message(self, text: str | None, sender: str = PEER, at: int = 0, mxid: str = "") -> str:
        self.next += 1
        mid = f"70{self.next}"
        meta = {} if text is None else {"preview": text}
        self.db.execute(
            "INSERT INTO message(bridge_id,id,mxid,room_id,room_receiver,sender_id,timestamp,metadata) VALUES ('b',?,?,?,?,?,?,?)",
            (f"{PEER}/{mid}", mxid or f"$in{self.next}", PEER, SELF, sender, (BASE + at) * 1_000_000, json.dumps(meta)),
        )
        return mid

    def job(self, number: int, state: str, body: str = "", kind: str = "m.text") -> str:
        mxid = f"$out{number}"
        self.db.execute(
            "INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state) VALUES (?,?,?,'!r','@u','',?,?,?,?)",
            (SELF, mxid, PEER, BASE + number, kind, body, state),
        )
        return mxid

    def sent(self, number: int, text: str | None, at: int | None = None) -> None:
        self.message(text, SELF, number + 2000 if at is None else at, self.job(number, "done"))

    def inbox(self, mid: str, payload: dict | None = None, at: int = 0) -> None:
        self.db.execute("INSERT INTO zalo_inbox VALUES (?,?,?,?,?,0)", (SELF, PEER, mid, BASE + at, json.dumps(payload) if payload else ""))

    def check(self, *expect: str, extra: tuple[str, ...] = ()) -> tuple[int, str]:
        self.db.commit()
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            code = check_reliability.run([
                str(self.path), "--chat", "test CHAT", "--since", START.isoformat(),
                "--until", (START + timedelta(hours=1)).isoformat(), "--expect", *expect, *extra,
            ])
        text = out.getvalue()
        for private in (SECRET, SELF, PEER, "$in", "$out", "Test chat"):
            self.assertNotIn(private, text)
        return code, text

    def test_clean_run_in_all_three_directions(self) -> None:
        for n in range(1, 4):
            self.sent(n, f"1b{n}")
            self.inbox(self.message(f"1Z{n}", at=n))
            self.message(f"1p{n}", SELF, at=n)
        self.message(SECRET, at=9)
        code, text = self.check("1b=3", "1z=3", "1p=3")
        self.assertEqual(code, 0, text)
        self.assertIn("1b  Beeper to Zalo: expected 3, bridged 3", text)
        self.assertIn("slowest: 2 s, median 2 s", text)
        self.assertIn("RESULT: nothing lost, doubled or waiting in the bridge's database", text)
        self.assertIn("1 other messages", text)
        self.assertNotIn("missing", text)

    def test_missing_duplicated_and_out_of_order(self) -> None:
        for n in (1, 2, 5, 4, 4):
            self.message(f"2z{n}", at=n)
        code, text = self.check("2z=5")
        self.assertEqual(code, 1)
        self.assertIn("missing: 1  2z3\n", text)
        self.assertIn("duplicated: 1  2z4\n", text)
        self.assertIn("out of order: 1\n", text)

    def test_unfinished_messages_are_not_called_lost(self) -> None:
        self.job(1, "queued", "2b1")
        self.job(2, "uncertain", "2b2")
        self.job(3, "queued", json.dumps({"msgtype": "m.file", "body": "2b3.bin"}), "m.file")
        self.inbox("1", {"Text": "2z1"})
        self.inbox("2", {"Text": SECRET, "Media": None})
        code, text = self.check("2b=4", "2z=1")
        self.assertEqual(code, 1)
        self.assertIn("missing: 1  2b4\n", text)
        self.assertIn("still waiting: 2  2b1 2b3\n", text)
        self.assertIn("unconfirmed: 1  2b2\n", text)
        self.assertIn("still waiting: 1  2z1\n", text)
        self.assertIn("Inbox:  2 due", text)
        self.assertIn("Outbox: 2 queued, 1 uncertain", text)

    def test_repeated_text_and_equal_times(self) -> None:
        for n in range(6):
            self.message("4z", at=n // 3)
        self.sent(1, "4b")
        code, text = self.check("4zx5", "4bx2")
        self.assertEqual(code, 1)
        self.assertIn("duplicated: 1  4z\n", text)
        self.assertIn("missing: 1  4b\n", text)
        self.assertIn("sharing a millisecond: 6\n", text)

    def test_copy_of_a_sent_message_is_a_duplicate(self) -> None:
        self.sent(1, "3b1")
        self.message("3b1", SELF, at=5)
        code, text = self.check("3b=1")
        self.assertEqual(code, 1)
        self.assertIn("duplicated: 1  3b1\n", text)

    def test_messages_sent_later_have_no_text(self) -> None:
        self.sent(1, "6b1")
        self.sent(2, None)
        self.job(3, "accepted")
        code, text = self.check("6b=3")
        self.assertEqual(code, 0, text)
        self.assertIn("Note: 2 from Beeper were sent later", text)
        code, text = self.check("6b=4")
        self.assertEqual(code, 1)
        self.assertIn("missing: 3  6b2 6b3 6b4\n", text)
        self.assertIn("Note: 2 from Beeper have no stored text", text)

    def test_label_needs_the_right_sender(self) -> None:
        self.message("5b1", PEER)
        self.message("5z1", SELF)
        code, text = self.check("5b=1", "5z=1")
        self.assertEqual((code, text.count("missing: 1")), (1, 2))

    def test_imported_history_counts(self) -> None:
        mid = self.message(None)
        self.db.execute("INSERT INTO zalo_phone_history(login_id,chat_id,msg_id,sender_id,from_self,ts,kind,text,media_url,file_name) "
                        "VALUES (?,?,?,?,0,?,'text','7z1','','')", (SELF, PEER, mid, PEER, BASE))
        self.assertEqual(self.check("7z=1")[0], 0)

    def test_placeholder_rows_are_not_messages(self) -> None:
        self.message("2p1", SELF, mxid="~fake:x")
        self.assertIn("missing: 1  2p1", self.check("2p=1")[1])

    def test_logs_give_delays_and_failures(self) -> None:
        mid = self.message("2z1")
        log = self.folder / "bridge.log"
        lines = [
            {"message": "Failed to send message part to Matrix", "chat_id": PEER, "message_id": mid, "error": SECRET},
            {"message": "Sent message part to Matrix", "chat_id": PEER, "message_id": mid,
             "time": (START + timedelta(seconds=42)).isoformat().replace("+", ".123456789+")},
            {"message": "Sent message part to Matrix", "chat_id": "1", "message_id": mid, "time": "x"},
        ]
        log.write_text("not json Sent message part to Matrix\n" + "\n".join(map(json.dumps, lines)), encoding="utf-8")
        code, text = self.check("2z=1", extra=("--log", str(log)))
        self.assertEqual(code, 0, text)
        self.assertIn("slowest: 42 s", text)
        self.assertIn("Note: 1 failed at least once", text)

    def test_text_copied_from_an_app(self) -> None:
        self.message("2z1")
        self.message("2z2", at=1)
        seen = self.folder / "seen.txt"
        seen.write_text(f"{SECRET} 12:05\n2z1\nName, 21:02: 2z2\n2z2\n12z1 2z1-x report2z1", encoding="utf-8")
        code, text = self.check("2z=2", extra=("--seen", f"beeper={seen}"))
        self.assertEqual(code, 1)
        self.assertIn("Shown in beeper:\n  2z: 2 of 2, duplicated 2z2\n", text)

    def test_wrong_input_is_refused_without_details(self) -> None:
        self.db.execute("INSERT INTO portal VALUES ('b','1',?,'!s',NULL,?)", (SELF, SECRET))
        self.db.commit()
        good = [str(self.path), "--since", "21:00", "--until", "21:01"]
        for args in (
            good + ["--chat", "Other", "--expect", "1z=1"],
            good + ["--chat", "Test chat", "--expect", "1x=1"],
            good + ["--chat", "Test chat", "--expect", "1z=1", "1z=2"],
            [str(self.path), "--chat", "Test chat", "--since", "soon", "--expect", "1z=1"],
            [str(self.folder / "none.db"), "--chat", "Test chat", "--since", "21:00", "--expect", "1z=1"],
        ):
            with self.assertRaises(check_reliability.UsageError) as caught:
                check_reliability.run(args)
            self.assertNotIn(SECRET, str(caught.exception))
        self.assertFalse((self.folder / "none.db").exists())

    def test_database_is_never_written(self) -> None:
        db = check_reliability.open_database(str(self.path))
        self.addCleanup(db.close)
        with self.assertRaises(sqlite3.OperationalError):
            db.execute("DELETE FROM message")


class NetworkCutTests(unittest.TestCase):
    """The cut needs root, so only its refusals are tested here."""

    def test_only_one_running_service_can_be_cut(self) -> None:
        service = "/user.slice/user-1.slice/user@1.service/app.slice/not-running.service"
        for args, code in (
            (["5"], 2), (["5", "/"], 2), (["5", "/user.slice"], 2), (["5", "/user.slice/user@1.service"], 2),
            (["0", service], 2), (["301", service], 2), (["x", service], 2), (["5", service + '" drop'], 2), (["5", service], 1),
        ):
            result = subprocess.run(["sh", str(ROOT / "scripts/cut_network.sh"), *args], capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, code, args)


if __name__ == "__main__":
    unittest.main()
