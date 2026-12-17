// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"testing"
)

type pollerFunc func(context.Context) ([]RemoteMessage, error)

func (f pollerFunc) Poll(ctx context.Context) ([]RemoteMessage, error) {
	return f(ctx)
}

func TestPollBaselineWaitsForSuccessfulPoll(t *testing.T) {
	client := &ZaloClient{seenMessages: make(map[string]struct{})}
	message := RemoteMessage{ChatID: "chat", ID: "message", Text: "hello", TimestampUnixMillis: 1700000000000}
	calls := 0
	poller := pollerFunc(func(context.Context) ([]RemoteMessage, error) {
		calls++
		if calls == 1 {
			return []RemoteMessage{message}, errors.New("temporary failure")
		}
		return []RemoteMessage{message}, nil
	})

	client.pollOnce(context.Background(), poller)
	if client.baselineReady {
		t.Fatal("baseline was marked ready after a failed poll")
	}
	client.pollOnce(context.Background(), poller)
	if !client.baselineReady {
		t.Fatal("baseline was not marked ready after a successful poll")
	}
}
