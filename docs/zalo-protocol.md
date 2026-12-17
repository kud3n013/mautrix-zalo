# Zalo PC protocol notes

This bridge uses the Zalo PC HTTP contract, not the Electron shell's local files.

## Evidence used

- Official package redirect: <https://zalo.me/download/zalo-pc?utm=90000&client_type=mac&os_version=11>
- Downloaded artifact: `ZaloSetup-universal-26.12.10.dmg`
- The bundle is a universal Mach-O containing an x86_64 slice.
- SHA-256: `6ab12a334cbfd57830aad367343e4f066bfa0c35bebd20f0f853e7c54bb07112`
- Independent protocol reference: <https://github.com/ctdoteam1110/ctdozlite>
- Additional endpoint index: <https://github.com/vnuh05/ReZalo>

The requested `craft-anything` capability was not available in this environment. The confirmation was therefore done against the official Zalo PC package and the two public protocol implementations above. No session cookie or account credential was used during the study.

The current DMG's embedded configuration reports `apiVersion: 699` and `apiType: 30`; the connector uses those values. The package is version `26.12.10`.

## Desktop QR login contract

The actual desktop login path is QR-based:

1. `GET {auth}/api/login/reqqr` with the IMEI, computer name, language, client time, type, and client version.
2. Poll the returned `chk_wait_scan` URL until the phone scans the QR code.
3. Poll `chk_wait_cfirm` until the phone confirms the login. The response sets `zpw_sek`.
4. Call `getLoginInfo` with that cookie to receive the encrypted session metadata.

The bridge uses the native PC QR flow by default. The login request creates a QR ticket with the official PC endpoint, waits for the phone to scan and confirm it, captures the server-issued `zpw_sek`, and then calls `getLoginInfo` with the same device identity.


```text
GET https://wpa.zaloapp.com/api/login/getLoginInfo
GET https://wpa.chat.zalo.me/api/login/getLoginInfo
```

The request uses Zalo's parameter-cipher v2:

1. Build `zcid` with AES-256-CBC and the PC client constant.
2. Generate `zcid_ext`.
3. Derive the AES key from the even/odd hex characters of `md5(zcid_ext)` and `zcid`.
4. Encrypt the JSON request parameters.
5. Add the `getlogininfo` sign key and the current `zpw_ver`/`zpw_type` values.

A successful response supplies `zpw_enk`, the numeric user id, display name, and a service map. `zpw_enk` is decoded into the AES key used for authenticated request payloads. The original `zpw_sek` remains both a cookie and an authentication header.

## Supported HTTP operations

The live session implements:

- `getfriends` for direct-chat discovery
- `sms` for direct text sends
- `get-last-msgs` for recent direct-chat messages
- a polling loop driven by `network.poll_interval_seconds`

Authenticated API payloads are AES-encrypted and sent as the `params` query/form field. Requests include `zpw_ver`, `zpw_type`, the Zalo PC user agent, origin/referer headers, and `zpw_sek`.

The first poll establishes a baseline so old messages are not replayed. Later unseen messages are converted into Matrix events.

## Deliberate limits

The bridge does not claim support for binary websocket sync, groups, media, stickers, reactions, typing, presence, read receipts, calls, or end-to-end encrypted Zalo chats. Those require separate wire captures and are not inferred from the HTTP endpoints above.
