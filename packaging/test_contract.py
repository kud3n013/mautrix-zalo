# SPDX-License-Identifier: AGPL-3.0-or-later
"""Packaging contract: bbctl bridgev2 config, docs, and entrypoints."""

from __future__ import annotations

import copy
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

from packaging.contract import check_document, check_mode  # noqa: E402
from packaging.merge import MergeError, merge_file, merge_text  # noqa: E402
from packaging.yamlsubset import YamlError, parse  # noqa: E402

EXAMPLE = ROOT / "config" / "bbctl-bridgev2.example.yaml"
NETWORK = ROOT / "config" / "network.example.yaml"
README = ROOT / "README.md"
DEVELOPMENT = ROOT / "docs" / "development.md"

REPLACEMENTS = {
    "APPSERVICE_ID_PLACEHOLDER": "appid_0123456789abcdef",
    "AS_TOKEN_PLACEHOLDER": "as_0123456789abcdef0123456789abcdef",
    "HS_TOKEN_PLACEHOLDER": "hs_0123456789abcdef0123456789abcdef",
    "ASMUX_LOGIN_TOKEN_PLACEHOLDER": "ax_0123456789abcdef0123456789abcdef",
    "PICKLE_KEY_PLACEHOLDER": "pk_0123456789abcdef0123456789abcdef",
}


def live_text() -> str:
    """Merged shape example with unique stand-in secrets, not a real login."""
    merged = merge_text(EXAMPLE.read_text(encoding="utf-8"), NETWORK.read_text(encoding="utf-8"))
    for old, new in REPLACEMENTS.items():
        if old not in merged:
            raise AssertionError(f"missing marker {old}")
        merged = merged.replace(old, new)
    return merged


def live_document() -> dict:
    document = parse(live_text())
    if not isinstance(document, dict):
        raise AssertionError("live document root is not a mapping")
    return document


class ParseAndMergeTests(unittest.TestCase):
    def test_network_example_is_the_section_bbctl_does_not_emit(self) -> None:
        document = parse(NETWORK.read_text(encoding="utf-8"))
        self.assertEqual(
            document["network"]["displayname_template"],
            "{{or .DisplayName .UserID}} (Zalo)",
        )
        self.assertEqual(document["network"]["poll_interval_seconds"], 5)

    def test_shape_example_parses_and_has_no_network_section(self) -> None:
        document = parse(EXAMPLE.read_text(encoding="utf-8"))
        self.assertNotIn("network", document)
        self.assertNotIn("command_prefix", document["bridge"])
        self.assertEqual(document["appservice"]["bot"]["username"], "sh-zalobot")
        self.assertEqual(document["appservice"]["username_template"], "sh-zalo_{{.}}")
        self.assertEqual(document["appservice"]["address"], "irrelevant")
        self.assertEqual(document["appservice"]["port"], 4000)
        self.assertEqual(document["homeserver"]["software"], "hungry")
        self.assertEqual(document["homeserver"]["domain"], "beeper.local")
        self.assertIs(document["homeserver"]["websocket"], True)
        self.assertIsNone(document["homeserver"]["status_endpoint"])
        self.assertEqual(
            document["database"]["uri"],
            "file:sh-zalo.db?_txlock=immediate",
        )
        self.assertEqual(document["logging"]["writers"][1]["filename"], "./logs/bridge.log")
        self.assertEqual(
            document["bridge"]["only_bridge_tags"],
            ["m.favourite", "m.lowpriority"],
        )
        self.assertEqual(
            document["bridge"]["permissions"],
            {"@exampleuser:beeper.com": "admin"},
        )
        self.assertEqual(
            document["double_puppet"]["secrets"]["beeper.com"],
            "as_token:AS_TOKEN_PLACEHOLDER",
        )

    def test_merge_is_idempotent_and_keeps_tokens(self) -> None:
        original = EXAMPLE.read_text(encoding="utf-8")
        network = NETWORK.read_text(encoding="utf-8")
        once = merge_text(original, network)
        twice = merge_text(once, network)
        self.assertEqual(once, twice)
        self.assertEqual(original.count("AS_TOKEN_PLACEHOLDER"), once.count("AS_TOKEN_PLACEHOLDER"))
        self.assertEqual(original.count("HS_TOKEN_PLACEHOLDER"), once.count("HS_TOKEN_PLACEHOLDER"))
        self.assertEqual(sum(1 for line in once.splitlines() if line == "network:"), 1)
        self.assertEqual(
            sum(1 for line in once.splitlines() if line.strip().startswith("command_prefix:")),
            1,
        )
        document = parse(once)
        self.assertEqual(document["bridge"]["command_prefix"], "!zalo")
        self.assertIn("Zalo", document["network"]["displayname_template"])

    def test_merge_fills_only_the_missing_piece(self) -> None:
        network = NETWORK.read_text(encoding="utf-8")
        already_network = network + "bridge:\n    split_portals: true\n"
        merged = merge_text(already_network, network)
        self.assertEqual(sum(1 for line in merged.splitlines() if line == "network:"), 1)
        self.assertIn("command_prefix: '!zalo'", merged)

        already_prefix = "bridge:\n    command_prefix: '!zalo'\n    split_portals: true\n"
        merged = merge_text(already_prefix, network)
        self.assertEqual(
            sum(1 for line in merged.splitlines() if "command_prefix:" in line),
            1,
        )
        self.assertTrue(merged.startswith(network if network.endswith("\n") else network + "\n"))

    def test_merge_rejects_a_file_that_is_not_bridge_config(self) -> None:
        with self.assertRaises(MergeError):
            merge_text("database:\n    type: sqlite3-fk-wal\n", NETWORK.read_text(encoding="utf-8"))

    def test_merge_file_preserves_mode_and_refuses_the_shape_example(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "config.yaml"
            path.write_text(EXAMPLE.read_text(encoding="utf-8"), encoding="utf-8")
            path.chmod(0o600)
            self.assertTrue(merge_file(path))
            self.assertFalse(merge_file(path))
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
            self.assertFalse(list(Path(tmp).glob(".config.yaml.merge-tmp")))
            document = parse(path.read_text(encoding="utf-8"))
            self.assertEqual(document["bridge"]["command_prefix"], "!zalo")

        before = EXAMPLE.read_text(encoding="utf-8")
        proc = subprocess.run(
            ["python3", str(ROOT / "scripts" / "merge_network_config.py"), str(EXAMPLE)],
            cwd=ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertIn("refusing to edit", proc.stderr)
        self.assertEqual(EXAMPLE.read_text(encoding="utf-8"), before)

    def test_parser_rejects_tabs_and_duplicate_keys(self) -> None:
        with self.assertRaises(YamlError):
            parse("bridge:\n\tport: 4000\n")
        with self.assertRaises(YamlError):
            parse("a: 1\na: 2\n")
        self.assertEqual(parse("command_prefix: '!zalo'\n")["command_prefix"], "!zalo")
        self.assertIsNone(parse("status_endpoint: null\n")["status_endpoint"])


class CheckerTests(unittest.TestCase):
    def setUp(self) -> None:
        self.document = live_document()
        errors = check_document(self.document)
        self.assertEqual(errors, [], errors)

    def test_shape_example_is_rejected(self) -> None:
        errors = check_document(parse(EXAMPLE.read_text(encoding="utf-8")))
        self.assertTrue(any("PLACEHOLDER" in error for error in errors), errors)
        blob = "\n".join(errors)
        self.assertNotIn("AS_TOKEN_PLACEHOLDER", blob)

    def test_mutations_are_rejected(self) -> None:
        cases = {
            "software": (["homeserver", "software"], "standard", "hungry"),
            "domain": (["homeserver", "domain"], "beeper.com", "beeper.local"),
            "websocket": (["homeserver", "websocket"], False, "websocket must be true"),
            "websocket string": (["homeserver", "websocket"], "true", "websocket must be true"),
            "address": (["homeserver", "address"], "https://matrix.example.com", "_hungryserv"),
            "appservice address": (
                ["appservice", "address"],
                "http://127.0.0.1:8080",
                "irrelevant",
            ),
            "port": (["appservice", "port"], 29342, "4000"),
            "template": (["appservice", "username_template"], "sh-zalo_{{id}}", "username_template"),
            "prefix": (["bridge", "command_prefix"], "!", "!zalo"),
            "poll": (["network", "poll_interval_seconds"], 0, "poll_interval"),
            "pickle": (["encryption", "pickle_key"], "bbctl", "bbctl"),
            "require": (["encryption", "require"], False, "encryption.require must be true"),
            "federate": (["matrix", "federate_rooms"], True, "federate_rooms must be false"),
            "split": (["bridge", "split_portals"], False, "split_portals must be true"),
            "relay": (["bridge", "relay", "enabled"], True, "relay.enabled must be false"),
            "ephemeral": (["appservice", "ephemeral_events"], False, "ephemeral_events must be true"),
            "public media": (["public_media", "enabled"], True, "public_media.enabled must be false"),
            "transactions": (["appservice", "async_transactions"], True, "async_transactions must be false"),
            "discovery": (["double_puppet", "allow_discovery"], True, "allow_discovery must be false"),
            "msc4190": (["encryption", "msc4190"], True, "msc4190 must be false"),
            "db type": (["database", "type"], "postgres", "sqlite3-fk-wal"),
            "db uri": (["database", "uri"], "file:other.db?_txlock=immediate", "sh-zalo"),
            "status": (["homeserver", "status_endpoint"], "https://example.invalid", "status_endpoint"),
            "ping": (["homeserver", "ping_interval_seconds"], 0, "ping_interval"),
        }
        for name, (path, value, needle) in cases.items():
            document = copy.deepcopy(self.document)
            _set(document, path, value)
            errors = check_document(document)
            self.assertTrue(errors, name)
            self.assertTrue(
                any(needle in error for error in errors),
                f"{name}: {errors}",
            )

    def test_structural_rejections(self) -> None:
        document = copy.deepcopy(self.document)
        del document["network"]
        self.assertTrue(any("displayname_template" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        document["bridge"]["permissions"] = {"*": "admin"}
        self.assertTrue(any("permissions" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        document["bridge"]["permissions"] = {"@ghost:beeper.local": "admin"}
        self.assertTrue(any("beeper.local" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        document["appservice"]["hs_token"] = document["appservice"]["as_token"]
        self.assertTrue(any("distinct" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        document["public_media"]["signing_key"] = "signing_key_0123456789abcdef"
        self.assertTrue(any("signing_key" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        document["logging"]["writers"] = [{"type": "stdout", "format": "pretty-colored"}]
        self.assertTrue(any("./logs/bridge.log" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        del document["homeserver"]["status_endpoint"]
        self.assertTrue(any("status_endpoint" in error for error in check_document(document)))

        document = copy.deepcopy(self.document)
        document["double_puppet"]["servers"]["beeper.local"] = document["homeserver"]["address"]
        self.assertTrue(any("double_puppet.servers" in error for error in check_document(document)))

        errors = check_document(
            {
                "sender_localpart": "sh-zalobot",
                "url": "websocket",
                "as_token": "x" * 20,
                "hs_token": "y" * 20,
            }
        )
        self.assertTrue(any("registration" in error for error in errors), errors)

    def test_mode_and_cli(self) -> None:
        text = live_text()
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "config.yaml"
            path.write_text(text, encoding="utf-8")
            path.chmod(0o644)
            proc = _check_cli(path)
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("0600", proc.stderr)
            self.assertNotIn(REPLACEMENTS["AS_TOKEN_PLACEHOLDER"], proc.stderr)

            path.chmod(0o600)
            proc = _check_cli(path)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertTrue(proc.stdout.startswith("ok "))
            self.assertEqual(check_mode(path), [])

        proc = _check_cli(EXAMPLE)
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertIn("PLACEHOLDER", proc.stderr)
        self.assertNotIn("AS_TOKEN_PLACEHOLDER", proc.stderr)


class OperatorSurfaceTests(unittest.TestCase):
    def test_readme_states_the_contract(self) -> None:
        text = README.read_text(encoding="utf-8")
        required = [
            "bbctl login",
            "bbctl config --type bridgev2 --param pickle_key=",
            "python3 scripts/merge_network_config.py",
            "python3 scripts/check_beeper_config.py",
            "mautrix-zalo -c",
            "bbctl whoami",
            "bbctl register --get --json sh-zalo",
            "bbctl delete sh-zalo",
            "Unsupported bridge type for bbctl run",
            "Too many arguments specified (flags must come before arguments)",
            "@sh-zalobot:beeper.local",
            "software: hungry",
            "file:sh-zalo.db?_txlock=immediate",
            "sh-zalo-sh-zalo.db",
            "./logs/bridge.log",
            ".config/bbctl/config.json",
            ".local/share/bbctl/prod",
            "0600",
            "pickle_key",
            "conn_replaced",
            "UNCONFIGURED",
            "CONNECTED",
            "STARTING",
            "BAD_CREDENTIALS",
            "SELF_HOST_REGISTERED",
            "#self-hosting:beeper.com",
            "VNG",
            "zpw_sek",
            "Synapse",
            "encryption.require",
            "one websocket",
            "chmod 0600",
            "mkdir -p logs",
            "29342",
            "4000",
            "officialBridges",
            "database_dir",
            "whoami --raw",
            "asmux",
            "The Dockerfile does not build in a tree that has no `go.mod`",
            "Do not modify bridge-manager",
        ]
        missing = [item for item in required if item not in text]
        self.assertEqual(missing, [], missing)

    def test_forbidden_commands_are_only_mentioned_as_rejected(self) -> None:
        needles = (
            "bbctl run",
            "bbctl proxy",
            "--address",
            "custom-startup-command",
            "mautrix-zalo -g",
            "mautrix-zalo -e",
        )
        files = [
            README,
            DEVELOPMENT,
            ROOT / "build.sh",
            ROOT / "docker-run.sh",
            ROOT / "Dockerfile",
            ROOT / "Dockerfile.ci",
            ROOT / "contrib" / "mautrix-zalo.service",
        ]
        for path in files:
            lines = path.read_text(encoding="utf-8").splitlines()
            for index, line in enumerate(lines):
                if not any(needle in line for needle in needles):
                    continue
                window = " ".join(lines[max(0, index - 1) : index + 1])
                self.assertRegex(
                    window,
                    r"(?i)\b(not|never|unsupported|ignoring|refuse|refuses|fail|fails|cannot|can't|no)\b|don't",
                    f"{path}:{index + 1}: {line}",
                )

    def test_entrypoints_do_not_launch_bbctl(self) -> None:
        build = (ROOT / "build.sh").read_text(encoding="utf-8")
        entry = (ROOT / "docker-run.sh").read_text(encoding="utf-8")
        dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
        self.assertIn("BINARY_NAME=mautrix-zalo", build)
        self.assertNotIn("bbctl run sh-zalo", build + entry + dockerfile)
        self.assertNotIn("\nRUN bbctl", dockerfile)
        self.assertIn("/usr/bin/mautrix-zalo", entry)
        self.assertIn('-c "$CONFIG"', entry)
        development = DEVELOPMENT.read_text(encoding="utf-8")
        self.assertIn("python3 -m unittest discover -s packaging -v", development)
        self.assertIn("BINARY_NAME=mautrix-zalo go tool maubuild", development)

    def test_shell_scripts_and_build_stub(self) -> None:
        for name in ("build.sh", "docker-run.sh"):
            proc = subprocess.run(
                ["sh", "-n", str(ROOT / name)],
                cwd=ROOT,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)

        # The integrated tree has go.mod, so running build.sh here would invoke
        # maubuild. Copy the script to a directory with no module and prove the
        # guard still refuses to fetch one or to call bbctl.
        script_text = (ROOT / "build.sh").read_text(encoding="utf-8")
        self.assertIn("BINARY_NAME=mautrix-zalo go tool maubuild", script_text)
        with tempfile.TemporaryDirectory() as tmp:
            script = Path(tmp) / "build.sh"
            script.write_text(script_text, encoding="utf-8")
            script.chmod(0o755)
            proc = subprocess.run(
                [str(script)],
                cwd=tmp,
                capture_output=True,
                text=True,
                check=False,
            )
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("go.mod", proc.stderr)
        self.assertIn("BINARY_NAME=mautrix-zalo", proc.stderr)
        self.assertNotIn("bbctl run sh-zalo", proc.stderr)

    def test_docker_entrypoint_gates(self) -> None:
        if os.geteuid() == 0:
            self.skipTest("entrypoint drop-privileges path needs a non-root test user")
        entry = ROOT / "docker-run.sh"
        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp)
            env = os.environ.copy()
            env["MAUTRIX_ZALO_DATA_DIR"] = str(data)
            missing = subprocess.run(
                ["sh", str(entry)],
                cwd=ROOT,
                capture_output=True,
                text=True,
                check=False,
                env=env,
            )
            self.assertEqual(missing.returncode, 1, missing.stderr)
            self.assertIn("bbctl config --type bridgev2", missing.stderr)
            self.assertIn("does not run bbctl", missing.stderr)

            config = data / "config.yaml"
            config.write_text(EXAMPLE.read_text(encoding="utf-8"), encoding="utf-8")
            unmerged = subprocess.run(
                ["sh", str(entry)],
                cwd=ROOT,
                capture_output=True,
                text=True,
                check=False,
                env=env,
            )
            self.assertEqual(unmerged.returncode, 1, unmerged.stderr)
            self.assertIn("network: section missing", unmerged.stderr)

            config.write_text(live_text(), encoding="utf-8")
            out = data / "ran"
            stub = data / "stub.sh"
            stub.write_text(
                "#!/bin/sh\nprintf '%s\\n' \"$PWD\" \"$@\" > \"$OUT\"\n",
                encoding="utf-8",
            )
            stub.chmod(0o755)
            env["MAUTRIX_ZALO_BINARY"] = str(stub)
            env["OUT"] = str(out)
            started = subprocess.run(
                ["sh", str(entry)],
                cwd=ROOT,
                capture_output=True,
                text=True,
                check=False,
                env=env,
            )
            self.assertEqual(started.returncode, 0, started.stderr)
            recorded = out.read_text(encoding="utf-8").splitlines()
            self.assertEqual(recorded[0], str(data))
            self.assertEqual(recorded[1:], ["-c", str(config)])
            self.assertTrue((data / "logs").is_dir())

    def test_license_is_agpl(self) -> None:
        text = (ROOT / "LICENSE").read_text(encoding="utf-8")
        self.assertIn("GNU AFFERO GENERAL PUBLIC LICENSE", text)
        self.assertIn("Version 3, 19 November 2007", text)


def _check_cli(path: Path) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["python3", str(ROOT / "scripts" / "check_beeper_config.py"), str(path)],
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=False,
    )


def _set(document: dict, path: list[str], value: object) -> None:
    cursor = document
    for part in path[:-1]:
        cursor = cursor[part]
    cursor[path[-1]] = value


if __name__ == "__main__":
    unittest.main()
