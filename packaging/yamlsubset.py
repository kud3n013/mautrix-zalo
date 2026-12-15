# SPDX-License-Identifier: AGPL-3.0-or-later
"""YAML subset parser for bbctl bridgev2 configs.

The subset is what `bbctl config --type bridgev2` emits and what the network
example adds: nested maps, lists of maps, flow lists, quoted keys, and
scalars. It is intentionally smaller than YAML 1.1. Tabs, anchors, and
merge keys are rejected.
"""

from typing import Any


class YamlError(ValueError):
    """The text is not in the bridge-config subset."""


def parse(text: str) -> Any:
    """Parse ``text`` and return a dict, list, or scalar at the document root."""
    lines = _content_lines(text)
    if not lines:
        return {}
    value, index = _parse_block(lines, 0, -1)
    if index != len(lines):
        number = lines[index][0]
        raise YamlError(f"line {number}: unexpected content after the document")
    return value


def _content_lines(text: str) -> list[tuple[int, int, str]]:
    parsed: list[tuple[int, int, str]] = []
    for number, raw in enumerate(text.splitlines(), 1):
        raw = raw.rstrip("\r")
        if not raw.strip() or raw.lstrip().startswith("#"):
            continue
        indent_chars = raw[: len(raw) - len(raw.lstrip(" "))]
        if "\t" in indent_chars or raw.startswith("\t"):
            raise YamlError(f"line {number}: tabs are not allowed")
        parsed.append((number, len(indent_chars), raw.strip()))
    return parsed


def _parse_block(lines: list[tuple[int, int, str]], index: int, parent_indent: int):
    if index >= len(lines) or lines[index][1] <= parent_indent:
        return {}, index
    _number, _indent, text = lines[index]
    if text.startswith("- "):
        return _parse_list(lines, index, lines[index][1])
    return _parse_map(lines, index, lines[index][1])


def _parse_map(lines: list[tuple[int, int, str]], index: int, indent: int):
    obj: dict = {}
    while index < len(lines):
        number, line_indent, text = lines[index]
        if line_indent < indent:
            break
        if line_indent > indent:
            raise YamlError(f"line {number}: unexpected indent")
        if text.startswith("- "):
            raise YamlError(f"line {number}: list item where a key was expected")
        key, value, explicit = _split_key(text, number)
        if key in obj:
            raise YamlError(f"line {number}: duplicate key {key!r}")
        index += 1
        if explicit:
            obj[key] = value
            continue
        child, index = _parse_block(lines, index, indent)
        obj[key] = child
    return obj, index


def _parse_list(lines: list[tuple[int, int, str]], index: int, indent: int):
    items: list = []
    while index < len(lines):
        number, line_indent, text = lines[index]
        if line_indent < indent:
            break
        if line_indent > indent:
            raise YamlError(f"line {number}: unexpected indent")
        if not text.startswith("- "):
            raise YamlError(f"line {number}: expected a list item")
        rest = text[2:].strip()
        index += 1
        if rest == "":
            child, index = _parse_block(lines, index, indent)
            items.append(child)
            continue
        if _looks_like_key(rest):
            key, value, explicit = _split_key(rest, number)
            item: dict = {}
            if explicit:
                item[key] = value
            else:
                child, index = _parse_block(lines, index, indent)
                item[key] = child
            if index < len(lines) and lines[index][1] > indent:
                extra, index = _parse_map(lines, index, lines[index][1])
                overlap = set(item) & set(extra)
                if overlap:
                    raise YamlError(
                        f"line {number}: duplicate key {sorted(overlap)[0]!r} in list item"
                    )
                item.update(extra)
            items.append(item)
            continue
        items.append(_parse_scalar(rest, number))
    return items, index


def _looks_like_key(text: str) -> bool:
    if text.startswith(("'", '"')):
        return True
    return ":" in text


def _split_key(text: str, number: int):
    if text.startswith(("'", '"')):
        key, end = _parse_quoted(text, 0, number)
        rest = text[end:].lstrip()
        if not rest.startswith(":"):
            raise YamlError(f"line {number}: expected ':' after quoted key")
        rest = rest[1:].strip()
    else:
        key, separator, rest = text.partition(":")
        if separator != ":":
            raise YamlError(f"line {number}: expected key: value")
        key = key.strip()
        rest = rest.strip()
        if not key:
            raise YamlError(f"line {number}: empty key")
    if rest == "":
        return key, None, False
    if rest == "{}":
        return key, {}, True
    if rest == "[]":
        return key, [], True
    if rest.startswith("["):
        return key, _parse_flow_list(rest, number), True
    return key, _parse_scalar(rest, number), True


def _parse_flow_list(text: str, number: int) -> list:
    if not text.endswith("]"):
        raise YamlError(f"line {number}: unclosed flow list")
    inner = text[1:-1].strip()
    if not inner:
        return []
    return [_parse_scalar(part.strip(), number) for part in inner.split(",")]


def _parse_scalar(text: str, number: int):
    if text.startswith(("'", '"')):
        value, end = _parse_quoted(text, 0, number)
        trailing = text[end:].strip()
        if trailing and not trailing.startswith("#"):
            raise YamlError(f"line {number}: trailing junk after quoted scalar")
        return value
    if " #" in text:
        text = text.split(" #", 1)[0].rstrip()
    if text in {"null", "Null", "NULL", "~"}:
        return None
    if text == "true":
        return True
    if text == "false":
        return False
    if text.startswith("-") and text[1:].isdigit() or text.isdigit():
        return int(text)
    return text


def _parse_quoted(text: str, start: int, number: int) -> tuple[str, int]:
    quote = text[start]
    index = start + 1
    chars: list[str] = []
    while index < len(text):
        char = text[index]
        if quote == "'" and char == "'":
            if index + 1 < len(text) and text[index + 1] == "'":
                chars.append("'")
                index += 2
                continue
            return "".join(chars), index + 1
        if quote == '"' and char == "\\":
            if index + 1 >= len(text):
                raise YamlError(f"line {number}: dangling escape")
            chars.append(text[index + 1])
            index += 2
            continue
        if char == quote:
            return "".join(chars), index + 1
        chars.append(char)
        index += 1
    raise YamlError(f"line {number}: unclosed quote")
