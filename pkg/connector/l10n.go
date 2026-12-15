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

package connector

import "go.mau.fi/util/l10n"

var L = l10n.NewNamespace("mautrix-zalo")

var (
	msgFlowCookiesName         = L.Define("login.flow.cookies.name", "Zalo cookies")
	msgFlowCookiesDescription  = L.Define("login.flow.cookies.description", "Provide the zpw_sek cookie from a Zalo web session. This bridge build does not contact Zalo.")
	msgStepCookiesInstructions = L.Define(
		"login.step.cookies.instructions",
		"The bridge will store zpw_sek only after a Zalo session client is configured. This build has no Zalo client, so submitting the cookie does not log in.",
	)
	msgStepCompleteInstructions = L.Define(
		"login.step.complete.instructions",
		"Stored a Zalo session for {name}. Messaging stays unavailable until that session client can list and send.",
		l10n.WithComment("name is the remote display name, or the remote user id when no name was returned"),
	)
)
