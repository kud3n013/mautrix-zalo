// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"html"
	"strconv"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// locationPart makes a Matrix location. The text has a link to a map, for
// clients that don't show locations. The link is built from the coordinates.
func locationPart(loc *zalolib.LiveLocation) *bridgev2.ConvertedMessagePart {
	coords := degrees(loc.Latitude) + "," + degrees(loc.Longitude)
	link := "https://maps.google.com/?q=" + coords
	label := "📍 Location"
	if loc.Current {
		label = "📍 Current location"
	}
	name := loc.Title
	if name == "" {
		name = coords
	}
	lines := []string{label + ": " + name}
	formatted := []string{html.EscapeString(label) + `: <a href="` + html.EscapeString(link) + `">` + event.TextToHTML(name) + "</a>"}
	if loc.Description != "" && loc.Description != name {
		lines = append(lines, loc.Description)
		formatted = append(formatted, event.TextToHTML(loc.Description))
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
		MsgType: event.MsgLocation, Body: strings.Join(append(lines, link), "\n"),
		Format: event.FormatHTML, FormattedBody: strings.Join(formatted, "<br>"),
		GeoURI: "geo:" + coords,
	}}
}

// degrees never uses an exponent, which a geo URI does not allow.
func degrees(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
