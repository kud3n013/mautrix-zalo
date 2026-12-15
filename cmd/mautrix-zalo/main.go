// mautrix-zalo - A Matrix-Zalo puppeting bridge.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

// Command mautrix-zalo is the bridgev2 process entrypoint.
// It does not speak the Zalo network. Session and messaging operations live
// behind pkg/connector.Session and return ErrNotImplemented until a client exists.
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

var m = mxmain.BridgeMain{
	Name:        "mautrix-zalo",
	Description: "A Matrix-Zalo puppeting bridge.",
	Version:     "26.12",
	SemCalVer:   true,
	Connector:   &connector.ZaloConnector{},
}

func main() {
	m.InitVersion(Tag, Commit, BuildTime)
	m.Run()
}
