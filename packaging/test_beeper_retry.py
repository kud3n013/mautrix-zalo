# SPDX-License-Identifier: Apache-2.0
"""The check of Beeper's transaction IDs, against invented servers only."""

from __future__ import annotations

import contextlib
import io
import json
import re
import sqlite3
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

from scripts import check_beeper_retry
from scripts.check_reliability import UsageError

TOKEN = "secret-token"


class Server(HTTPServer):
    remembers = True
    status = 200

    def __init__(self) -> None:
        super().__init__(("127.0.0.1", 0), Handler)
        self.requests: list[tuple[str, dict]] = []
        self.events: dict[str, str] = {}


class Handler(BaseHTTPRequestHandler):
    server: Server

    def do_PUT(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        known = self.server.remembers and self.server.events.get(self.path)
        event = known or f"$private{len(self.server.requests)}"
        self.server.events[self.path] = event
        self.server.requests.append((self.path, body))
        allowed = self.headers["Authorization"] == f"Bearer {TOKEN}"
        self.send_response(self.server.status if allowed else 401)
        self.end_headers()
        self.wfile.write(json.dumps({"event_id": event}).encode())

    def log_message(self, *args: object) -> None:
        pass


class RetryCheckTests(unittest.TestCase):
    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.server = Server()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.config = Path(folder.name) / "config.yaml"
        self.configure(f"http://127.0.0.1:{self.server.server_port}")
        self.database = Path(folder.name) / "bridge.db"
        with contextlib.closing(sqlite3.connect(self.database)) as db:
            db.executescript("""
                CREATE TABLE portal (bridge_id TEXT, id TEXT, receiver TEXT, mxid TEXT, other_user_id TEXT, name TEXT);
                CREATE TABLE ghost (bridge_id TEXT, id TEXT, name TEXT);
                CREATE TABLE user_login (bridge_id TEXT, id TEXT, user_mxid TEXT);
                CREATE TABLE message (bridge_id TEXT, room_id TEXT, room_receiver TEXT, sender_id TEXT, sender_mxid TEXT, timestamp BIGINT);
                INSERT INTO portal VALUES ('b','8','9','!private:local','8','');
                INSERT INTO ghost VALUES ('b','8','Test chat');
                INSERT INTO user_login VALUES ('b','9','@me:test');
                INSERT INTO message VALUES ('b','8','9','8','@zalo_8:test',1), ('b','8','9','9','@me:test',2);
            """)

    def configure(self, address: str) -> None:
        self.config.write_text(f"homeserver:\n  address: {address}\nappservice:\n  as_token: {TOKEN}\n", encoding="utf-8")

    def check(self, *extra: str) -> tuple[int, str]:
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            code = check_beeper_retry.run([str(self.config), str(self.database), "--chat", "Test chat", *extra])
        for private in (TOKEN, "private", "@me", "@zalo", "Test chat"):
            self.assertNotIn(private, out.getvalue())
        return code, out.getvalue()

    def test_recognized_and_repeated_later(self) -> None:
        code, output = self.check()
        self.assertEqual(code, 0, output)
        paths = [path for path, _ in self.server.requests]
        self.assertEqual((paths[0], paths[2]), (paths[1], paths[3]))
        self.assertIn("/send/m.room.message/", paths[0])
        self.assertTrue(paths[0].endswith("?user_id=%40zalo_8%3Atest") and paths[2].endswith("?user_id=%40me%3Atest"))
        # What is sent as the user must not be a message, or it would go to Zalo.
        self.assertNotIn("m.room", paths[2])
        self.assertNotEqual(self.server.requests[0][1], self.server.requests[1][1])
        again = re.search(r"--repeat (\S+)", output)
        assert again
        self.assertEqual(self.check("--repeat", again[1])[0], 0)
        self.assertEqual(len(self.server.requests), 6)
        self.server.events.clear()  # The server forgot.
        code, output = self.check("--repeat", again[1])
        self.assertEqual((code, output.count("a NEW event")), (1, 2))

    def test_server_that_ignores_transactions(self) -> None:
        self.server.remembers = False
        code, output = self.check()
        self.assertEqual(code, 1)
        self.assertIn("did not recognize", output)
        self.assertNotIn("--repeat", output)

    def test_problems_reveal_nothing(self) -> None:
        self.server.status = 403
        with self.assertRaisesRegex(UsageError, "^Beeper refused the request with status 403$"):
            self.check()
        with self.assertRaisesRegex(UsageError, "^--repeat needs"):
            self.check("--repeat", "x")
        self.configure("http://example.org")
        with self.assertRaisesRegex(UsageError, "https"):
            self.check()


if __name__ == "__main__":
    unittest.main()
