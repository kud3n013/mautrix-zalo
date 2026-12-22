// SPDX-License-Identifier: Apache-2.0

package connector

import "context"

type connectable interface {
	Connect(context.Context)
}

// connectNewLogin starts the remote client immediately after a login is stored.
// UserLogin.NewLogin only loads the client; bridge startup is what normally
// calls Connect for persisted logins, so newly-created logins need this extra
// step explicitly.
func connectNewLogin(ctx context.Context, client connectable) {
	if client == nil {
		return
	}
	client.Connect(ctx)
}

// startLoginPhoneSync offers the phone history sync after a new login, as
// Zalo PC does, unless network.phone_sync_on_login is false.
func startLoginPhoneSync(main *ZaloConnector, client any) {
	zc, ok := client.(*ZaloClient)
	if !ok || zc == nil || main == nil || !main.Config.SyncPhoneOnLogin() || zc.login == nil {
		return
	}
	zc.setFirstSync(zc.login.Log.WithContext(zc.login.Bridge.BackgroundCtx), firstSyncTransfer)
	if err := zc.StartPhoneSync("login", nil); err != nil {
		zc.login.Log.Warn().Err(err).Msg("Failed to start phone history sync after login")
	}
}
