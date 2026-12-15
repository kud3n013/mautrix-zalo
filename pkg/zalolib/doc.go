// Package zalolib is the Zalo protocol boundary for mautrix-zalo.
//
// The open zalo-for-linux tree is an Electron shell around a proprietary
// client. It does not contain chat HTTP paths, socket frames, or a login
// exchange. This package models only the behaviors that tree actually
// implements or names:
//
//   - the zpw_sek session cookie and the SHA-256 offline-cache key
//     (plugins/offline/store.ts sessionKey)
//   - the version-1 login record validRecord checks, including the server
//     clock rebase (plugins/offline/store.ts, renderer.ts)
//   - session rejection codes and the network-versus-auth split
//     (plugins/offline/renderer.ts)
//   - renderer message fields used by the recall hook
//     (plugins/recalled-messages/log.ts)
//   - BinNet tag numbers, without a decoder
//     (native/addons/db-cross-v4/src/binnet.rs)
//
// Connect, Login, Send of text, FetchEvents, and DownloadMedia return
// ErrProtocolUnavailable. Calls, media upload, BinNet encode, and recall-body
// retention return ErrUnsupported. Nothing here imports mautrix or dials
// the network. Cookie values and decryptKey must not be logged; formatting
// and LogValue redact them.
package zalolib
