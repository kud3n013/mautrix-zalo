#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Check a bbctl --type bridgev2 config before starting mautrix-zalo.

Prints key names only. It does not print token values.
"""

from __future__ import annotations

import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from packaging.contract import check_document, check_mode  # noqa: E402
from packaging.yamlsubset import YamlError, parse  # noqa: E402


def main(argv: list[str]) -> int:
    if len(argv) != 2:
        print("usage: check_beeper_config.py CONFIG.yaml", file=sys.stderr)
        return 2
    path = Path(argv[1])
    if not path.is_file():
        print(f"not a file: {path}", file=sys.stderr)
        return 2
    try:
        document = parse(path.read_text(encoding="utf-8"))
    except (OSError, YamlError) as exc:
        print(str(exc), file=sys.stderr)
        return 1
    errors = check_mode(path) + check_document(document)
    if errors:
        for error in errors:
            print(error, file=sys.stderr)
        return 1
    print(f"ok {path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
