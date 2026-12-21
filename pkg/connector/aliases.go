// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"fmt"

	"go.mau.fi/util/dbutil"
)

const aliasSchema = `CREATE TABLE IF NOT EXISTS zalo_message_alias (
 login_id TEXT NOT NULL, chat TEXT NOT NULL, sender TEXT NOT NULL,
 client_id TEXT NOT NULL, canonical TEXT NOT NULL, server_id TEXT NOT NULL,
 PRIMARY KEY(login_id,chat,sender,client_id))`

// A client-only event can arrive before the assigned server ID. Preserve the
// first visible identity so later copies from phone history use the same key.
// An independent server ID always wins over a reused millisecond client ID.
func canonicalMessageID(ctx context.Context, db *dbutil.Database, login, chat, sender, clientID, mid string) (string, error) {
	if sender == "" || clientID == "" || clientID == "0" || mid == "" {
		return mid, nil
	}
	// The inbox and Matrix mapping keys include the chat but not the sender.
	// Client IDs are device-local millisecond values. Scope provisional IDs by
	// sender, retaining the canonical key of any pre-upgrade alias on conflict.
	server := mid
	if mid == clientID {
		server = ""
		mid = fmt.Sprintf("client:%d:%s:%s", len(sender), sender, clientID)
	}
	var canonical, assigned string
	err := db.QueryRow(ctx, `INSERT INTO zalo_message_alias(login_id,chat,sender,client_id,canonical,server_id)
 VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT(login_id,chat,sender,client_id)
 DO UPDATE SET server_id=CASE WHEN zalo_message_alias.server_id='' THEN excluded.server_id ELSE zalo_message_alias.server_id END
 RETURNING canonical,server_id`, login, chat, sender, clientID, mid, server).Scan(&canonical, &assigned)
	if err != nil {
		return "", err
	}
	if server != "" && server != assigned {
		return server, nil
	}
	return canonical, nil
}
