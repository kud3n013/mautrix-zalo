// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"slices"

	"github.com/rs/zerolog"
)

type userLoader interface {
	LoadUsers(ctx context.Context, userIDs []string) error
}

// loadHistorySenders fills the session's profile cache for one page. A
// failure only means bridgev2 asks for each sender itself, as before.
func (c *ZaloClient) loadHistorySenders(ctx context.Context, rows []historyRow) {
	loader, ok := c.session.(userLoader)
	if !ok {
		return
	}
	var ids []string
	for _, row := range rows {
		if !row.FromSelf && row.SenderID != "" && row.SenderID != "0" && !slices.Contains(ids, row.SenderID) {
			ids = append(ids, row.SenderID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if err := loader.LoadUsers(ctx, ids); err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Int("senders", len(ids)).Msg("Could not preload history senders")
	}
}
