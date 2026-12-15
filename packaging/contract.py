# SPDX-License-Identifier: AGPL-3.0-or-later
"""Checks for a config produced by ``bbctl config --type bridgev2``."""

from __future__ import annotations

import stat
from pathlib import Path
from typing import TypeGuard

MARKER = ("PLACEHOLDER", "REPLACE_ME")
MIN_SECRET_LENGTH = 16

# Keys that must be boolean true. Paths are from the document root.
MUST_BE_TRUE = (
    ("homeserver", "async_media"),
    ("appservice", "ephemeral_events"),
    ("encryption", "allow"),
    ("encryption", "default"),
    ("encryption", "require"),
    ("encryption", "appservice"),
    ("bridge", "personal_filtering_spaces"),
    ("bridge", "split_portals"),
)

# Keys that must be boolean false. Leaving these on fights the bbctl template
# or opens a path this bridge does not implement.
MUST_BE_FALSE = (
    ("encryption", "msc4190"),
    ("matrix", "federate_rooms"),
    ("double_puppet", "allow_discovery"),
    ("public_media", "enabled"),
    ("direct_media", "enabled"),
    ("appservice", "async_transactions"),
    ("bridge", "relay", "enabled"),
)


def check_document(doc: object) -> list[str]:
    """Return human-readable errors. An empty list means the document is acceptable."""
    errors: list[str] = []
    if not isinstance(doc, dict):
        return ["config root must be a mapping, not a registration list or scalar"]
    if "sender_localpart" in doc or ("hs_token" in doc and "appservice" not in doc):
        errors.append(
            "this looks like an appservice registration; Beeper config is the "
            "bridgev2 YAML from bbctl config --type bridgev2, not mautrix-zalo -g"
        )
    _reject_markers(doc, errors)

    bridge_name = _bridge_name(doc, errors)
    _require_flags(doc, errors)
    _check_homeserver(doc, errors)
    _check_appservice(doc, bridge_name, errors)
    _check_database(doc, bridge_name, errors)
    _check_permissions(doc, errors)
    _check_double_puppet(doc, errors)
    _check_secrets(doc, errors)
    _check_network(doc, errors)
    _check_logging(doc, errors)
    _check_command_prefix(doc, errors)
    return errors


def check_mode(path: Path) -> list[str]:
    """Reject a config file that is readable by group or other."""
    mode = stat.S_IMODE(path.stat().st_mode)
    if mode & 0o077:
        return [
            f"mode is {mode:04o}; chmod 0600 "
            "(the file holds as_token, hs_token, and the asmux login token)"
        ]
    return []


def _reject_markers(doc: dict, errors: list[str]) -> None:
    found: list[str] = []

    def walk(value: object) -> None:
        if isinstance(value, str):
            for marker in MARKER:
                if marker in value and marker not in found:
                    found.append(marker)
        elif isinstance(value, dict):
            for item in value.values():
                walk(item)
        elif isinstance(value, list):
            for item in value:
                walk(item)

    walk(doc)
    if found:
        errors.append(
            "config contains "
            + " and ".join(found)
            + "; this is an example shape, not a file bbctl wrote"
        )


def _bridge_name(doc: dict, errors: list[str]) -> str | None:
    username = _get(doc, ("appservice", "bot", "username"))
    if not isinstance(username, str) or not username.endswith("bot") or len(username) <= 3:
        errors.append("appservice.bot.username must be the bridge name plus 'bot' (sh-zalobot)")
        return None
    return username[: -len("bot")]


def _require_flags(doc: dict, errors: list[str]) -> None:
    for path in MUST_BE_TRUE:
        value = _get(doc, path)
        if value is not True:
            errors.append(f"{_dot(path)} must be true")
    for path in MUST_BE_FALSE:
        value = _get(doc, path)
        if value is not False:
            errors.append(f"{_dot(path)} must be false")
    homeserver = doc.get("homeserver")
    if not isinstance(homeserver, dict) or "status_endpoint" not in homeserver or homeserver["status_endpoint"] is not None:
        errors.append(
            "homeserver.status_endpoint must be null; "
            "report state on the appservice websocket, not that HTTP hook"
        )


def _check_homeserver(doc: dict, errors: list[str]) -> None:
    software = _get(doc, ("homeserver", "software"))
    if software != "hungry":
        errors.append(
            "homeserver.software must be hungry (Synapse and other standard homeservers are not this setup)"
        )
    if _get(doc, ("homeserver", "domain")) != "beeper.local":
        errors.append("homeserver.domain must be beeper.local")
    address = _get(doc, ("homeserver", "address"))
    if not isinstance(address, str) or not address.startswith("https://") or "/_hungryserv/" not in address:
        errors.append(
            "homeserver.address must be the https hungryserv URL bbctl wrote "
            "(it contains /_hungryserv/ and is not a stable host to hardcode)"
        )
    ping = _get(doc, ("homeserver", "ping_interval_seconds"))
    if not _is_int(ping):
        errors.append("homeserver.ping_interval_seconds must be a positive integer (bbctl writes 180)")
    elif ping < 1:
        errors.append("homeserver.ping_interval_seconds must be a positive integer (bbctl writes 180)")
    if _get(doc, ("homeserver", "websocket")) is not True:
        errors.append("homeserver.websocket must be true; do not use bbctl proxy")


def _check_appservice(doc: dict, bridge_name: str | None, errors: list[str]) -> None:
    if _get(doc, ("appservice", "address")) != "irrelevant":
        errors.append(
            "appservice.address must stay irrelevant; "
            "do not use bbctl proxy and do not pass --address"
        )
    if _get(doc, ("appservice", "port")) != 4000:
        errors.append(
            "appservice.port must stay 4000, the port bbctl wrote. "
            "Do not replace it with the connector DefaultPort. Beeper does not dial either port"
        )
    if bridge_name is not None:
        expected = f"{bridge_name}_{{{{.}}}}"
        if _get(doc, ("appservice", "username_template")) != expected:
            errors.append(
                f"appservice.username_template must be {expected} so ghost localparts match the registration"
            )
    as_token = _get(doc, ("appservice", "as_token"))
    hs_token = _get(doc, ("appservice", "hs_token"))
    _require_secret("appservice.as_token", as_token, errors)
    _require_secret("appservice.hs_token", hs_token, errors)
    if isinstance(as_token, str) and as_token == hs_token:
        errors.append("appservice.as_token and appservice.hs_token must be the two distinct tokens bbctl wrote")
    app_id = _get(doc, ("appservice", "id"))
    if not isinstance(app_id, str) or not app_id.strip():
        errors.append("appservice.id must be the server-assigned id bbctl wrote")
    if _get(doc, ("provisioning", "prefix")) != "/_matrix/provision":
        errors.append("provisioning.prefix must stay /_matrix/provision")


def _check_database(doc: dict, bridge_name: str | None, errors: list[str]) -> None:
    if _get(doc, ("database", "type")) != "sqlite3-fk-wal":
        errors.append("database.type must be sqlite3-fk-wal, the type bbctl generates")
    uri = _get(doc, ("database", "uri"))
    if not isinstance(uri, str) or not uri.startswith("file:") or "_txlock=immediate" not in uri:
        errors.append("database.uri must be the file: URI bbctl wrote, including _txlock=immediate")
    elif bridge_name is not None and bridge_name not in uri:
        errors.append(f"database.uri must contain the bridge name {bridge_name}")


def _check_permissions(doc: dict, errors: list[str]) -> None:
    perms = _get(doc, ("bridge", "permissions"))
    if not isinstance(perms, dict) or len(perms) != 1:
        errors.append("bridge.permissions must contain exactly the one Beeper user bbctl wrote, at admin")
        return
    for mxid, level in perms.items():
        if level != "admin":
            errors.append("bridge.permissions must grant admin to that user and nothing else")
        if mxid in {"*", "beeper.com", "beeper.local"} or (isinstance(mxid, str) and mxid.endswith(":beeper.local")):
            errors.append(
                "bridge.permissions must be the human @user:beeper.com id, "
                "not *, not a domain, and not a beeper.local ghost"
            )
        elif not isinstance(mxid, str) or not mxid.startswith("@") or mxid.count(":") != 1:
            errors.append("bridge.permissions key must be one Matrix user id")


def _check_double_puppet(doc: dict, errors: list[str]) -> None:
    servers = _get(doc, ("double_puppet", "servers"))
    secrets = _get(doc, ("double_puppet", "secrets"))
    if not isinstance(servers, dict) or set(servers) != {"beeper.com"}:
        errors.append("double_puppet.servers must contain only beeper.com, pointed at the hungry URL")
    elif servers.get("beeper.com") != _get(doc, ("homeserver", "address")):
        errors.append("double_puppet.servers.beeper.com must equal homeserver.address")
    as_token = _get(doc, ("appservice", "as_token"))
    expected = f"as_token:{as_token}" if isinstance(as_token, str) else None
    if not isinstance(secrets, dict) or set(secrets) != {"beeper.com"}:
        errors.append("double_puppet.secrets must contain only beeper.com")
    elif secrets.get("beeper.com") != expected:
        errors.append(
            "double_puppet.secrets.beeper.com must be as_token: followed by appservice.as_token"
        )


def _check_secrets(doc: dict, errors: list[str]) -> None:
    shared = _get(doc, ("provisioning", "shared_secret"))
    _require_secret("provisioning.shared_secret", shared, errors)
    signing = _get(doc, ("public_media", "signing_key"))
    _require_secret("public_media.signing_key", signing, errors)
    if isinstance(shared, str) and isinstance(signing, str) and shared != signing:
        errors.append(
            "public_media.signing_key must equal provisioning.shared_secret "
            "(bbctl sets both to the asmux login token)"
        )
    pickle = _get(doc, ("encryption", "pickle_key"))
    _require_secret("encryption.pickle_key", pickle, errors)
    if pickle == "bbctl":
        errors.append(
            "encryption.pickle_key must not be the shared default bbctl; "
            "pass --param pickle_key= a long random value on the first bbctl config and do not rotate it"
        )


def _check_network(doc: dict, errors: list[str]) -> None:
    template = _get(doc, ("network", "displayname_template"))
    if not isinstance(template, str) or "UserID" not in template or "Zalo" not in template:
        errors.append(
            "network.displayname_template must mention UserID and Zalo "
            "(bbctl does not emit the network section; merge config/network.example.yaml)"
        )
    interval = _get(doc, ("network", "poll_interval_seconds"))
    if not _is_int(interval):
        errors.append("network.poll_interval_seconds must be an integer from 5 to 3600")
    elif not 5 <= interval <= 3600:
        errors.append("network.poll_interval_seconds must be an integer from 5 to 3600")


def _check_logging(doc: dict, errors: list[str]) -> None:
    writers = _get(doc, ("logging", "writers"))
    if not isinstance(writers, list):
        errors.append("logging.writers must include the bbctl file writer ./logs/bridge.log")
        return
    filenames = [
        item.get("filename")
        for item in writers
        if isinstance(item, dict)
    ]
    if "./logs/bridge.log" not in filenames:
        errors.append(
            "logging.writers must include filename ./logs/bridge.log; "
            "create the logs directory before starting or the file writer fails"
        )


def _check_command_prefix(doc: dict, errors: list[str]) -> None:
    if _get(doc, ("bridge", "command_prefix")) != "!zalo":
        errors.append(
            "bridge.command_prefix must be !zalo "
            "(bbctl omits it, and the framework default is !)"
        )


def _require_secret(label: str, value: object, errors: list[str]) -> None:
    if not isinstance(value, str) or len(value) < MIN_SECRET_LENGTH or any(c.isspace() for c in value):
        errors.append(
            f"{label} must be the non-empty secret bbctl wrote "
            f"(at least {MIN_SECRET_LENGTH} characters, no spaces)"
        )


def _get(doc: dict, path: tuple[str, ...]) -> object:
    current: object = doc
    for part in path:
        if not isinstance(current, dict) or part not in current:
            return None
        current = current[part]
    return current


def _dot(path: tuple[str, ...]) -> str:
    return ".".join(path)


def _is_int(value: object) -> TypeGuard[int]:
    return isinstance(value, int) and not isinstance(value, bool)
