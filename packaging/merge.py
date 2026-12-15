# SPDX-License-Identifier: AGPL-3.0-or-later
"""Insert the Zalo network section into a bbctl bridgev2 config."""

from __future__ import annotations

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
NETWORK_EXAMPLE = ROOT / "config" / "network.example.yaml"
CONFIG_DIR = ROOT / "config"

_COMMAND_PREFIX = re.compile(r"^[ ]*command_prefix:[ ]", re.MULTILINE)
_ROOT_NETWORK = re.compile(r"^network:[ ]*$", re.MULTILINE)
_ROOT_BRIDGE = re.compile(r"^bridge:[ ]*$", re.MULTILINE)

COMMAND_PREFIX_BLOCK = (
    "    # Commands outside the management room. bbctl omits this for\n"
    "    # --type bridgev2, and bridgev2 then defaults to \"!\".\n"
    "    command_prefix: '!zalo'\n"
)


class MergeError(ValueError):
    """The file is not a bbctl bridge config we can edit safely."""


def merge_text(config_text: str, network_text: str) -> str:
    """Return ``config_text`` with a root ``network:`` block and ``!zalo``.

    Existing ``network:`` and ``command_prefix`` keys are left untouched.
    Tokens, database URIs, and every other line are copied through.
    """
    if not network_text.endswith("\n"):
        network_text += "\n"
    if "\t" in config_text or "\t" in network_text:
        raise MergeError("tabs are not allowed in bridge config")
    if any(line.strip() == "---" for line in config_text.splitlines()):
        raise MergeError("refusing to edit a multi-document YAML file")

    updated = config_text
    if not updated.endswith("\n"):
        updated += "\n"
    if _ROOT_NETWORK.search(updated) is None:
        updated = network_text + updated
    if _COMMAND_PREFIX.search(updated) is None:
        match = _ROOT_BRIDGE.search(updated)
        if match is None:
            raise MergeError("no root bridge: key; this is not a bbctl bridgev2 config")
        insert_at = match.end()
        if updated[insert_at:insert_at + 1] == "\n":
            insert_at += 1
        updated = updated[:insert_at] + COMMAND_PREFIX_BLOCK + updated[insert_at:]
    return updated


def merge_file(path: Path, network_path: Path = NETWORK_EXAMPLE) -> bool:
    """Merge ``network_path`` into ``path``. Return True if the file changed.

    Refuses paths inside this repo's ``config/`` directory so the shape
    example cannot be turned into something that looks runnable.
    """
    resolved = path.resolve()
    if _is_inside(resolved, CONFIG_DIR.resolve()):
        raise MergeError(
            f"refusing to edit {resolved}: copy the bbctl output out of config/ first"
        )
    original_mode = path.stat().st_mode
    original = path.read_text(encoding="utf-8")
    network = network_path.read_text(encoding="utf-8")
    updated = merge_text(original, network)
    if updated == original:
        return False
    temporary = path.with_name(f".{path.name}.merge-tmp")
    temporary.write_text(updated, encoding="utf-8")
    temporary.chmod(original_mode & 0o777)
    temporary.replace(path)
    return True


def _is_inside(path: Path, parent: Path) -> bool:
    try:
        path.relative_to(parent)
    except ValueError:
        return False
    return True
