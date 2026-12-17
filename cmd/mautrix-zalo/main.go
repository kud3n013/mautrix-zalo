// SPDX-License-Identifier: Apache-2.0

// Command mautrix-zalo is the bridgev2 process entrypoint.
package main

import (
	"go.mau.fi/mautrix-zalo/pkg/connector"

	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
)

// Filled at build time with -X. Left unknown in source builds.
var (
	Tag       = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

var zaloConnector = &connector.ZaloConnector{OpenSession: connector.OpenLiveSession}

var m = mxmain.BridgeMain{
	Name:        "mautrix-zalo",
	Description: "A Matrix-Zalo puppeting bridge.",
	Version:     "26.12",
	SemCalVer:   true,
	Connector:   zaloConnector,
}

func main() {
	m.InitVersion(Tag, Commit, BuildTime)
	m.Run()
}
