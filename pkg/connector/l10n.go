// SPDX-License-Identifier: Apache-2.0

package connector

import "go.mau.fi/util/l10n"

var L = l10n.NewNamespace("mautrix-zalo")

var (
	msgFlowQRName              = L.Define("login.flow.qr.name", "Zalo QR code")
	msgFlowQRDescription       = L.Define("login.flow.qr.description", "Scan a QR code with the Zalo mobile app. The bridge creates a native Zalo PC session.")
	msgStepQRInstructions      = L.Define("login.step.qr.instructions", "Scan the QR code with Zalo on your phone. Approve the login on your phone when prompted.")
	msgFlowCookiesName         = L.Define("login.flow.cookies.name", "Zalo cookies")
	msgFlowCookiesDescription  = L.Define("login.flow.cookies.description", "Provide the zpw_sek cookie from a Zalo web session. The bridge exchanges it for an authenticated Zalo API session.")
	msgStepCookiesInstructions = L.Define(
		"login.step.cookies.instructions",
		"Submit the zpw_sek cookie from an active Zalo web session. The bridge will validate it with Zalo and store the resulting session metadata.",
	)
	msgStepCompleteInstructions = L.Define(
		"login.step.complete.instructions",
		"Stored and validated a Zalo session for {name}. Direct text chats are now available; groups and rich message types are not supported.",
		l10n.WithComment("name is the remote display name, or the remote user id when no name was returned"),
	)
)
