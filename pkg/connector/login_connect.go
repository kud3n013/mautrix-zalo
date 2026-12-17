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
