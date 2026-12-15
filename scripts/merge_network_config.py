#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Insert config/network.example.yaml into a bbctl bridgev2 config."""

from __future__ import annotations

import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from packaging.merge import MergeError, merge_file  # noqa: E402


def main(argv: list[str]) -> int:
    if len(argv) != 2:
        print("usage: merge_network_config.py CONFIG.yaml", file=sys.stderr)
        return 2
    path = Path(argv[1])
    if not path.is_file():
        print(f"not a file: {path}", file=sys.stderr)
        return 2
    try:
        changed = merge_file(path)
    except (MergeError, OSError) as exc:
        print(str(exc), file=sys.stderr)
        return 1
    if changed:
        print(f"updated {path}")
    else:
        print(f"unchanged {path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
