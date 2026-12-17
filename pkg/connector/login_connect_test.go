// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"testing"
)

type connectProbe struct {
	called bool
	ctx    context.Context
}

func (p *connectProbe) Connect(ctx context.Context) {
	p.called = true
	p.ctx = ctx
}

func TestConnectNewLoginStartsRemoteClient(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, "bridge")
	probe := &connectProbe{}

	connectNewLogin(ctx, probe)

	if !probe.called {
		t.Fatal("new login did not start its remote client")
	}
	if probe.ctx != ctx {
		t.Fatal("new login did not pass through the bridge context")
	}
}
