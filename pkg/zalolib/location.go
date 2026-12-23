package zalolib

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// LiveLocation is a place on a map. The coordinates are decimal degrees.
type LiveLocation struct {
	Latitude    float64
	Longitude   float64
	Title       string
	Description string
	// Current marks the sender's own position, not a chosen place.
	Current bool
}

// classifyLiveLocation reads the fields that the web client uses: title and
// description from the content, and the coordinates from its params, which are
// a JSON string.
func classifyLiveLocation(msg *LiveMessage, obj map[string]json.RawMessage) {
	params := contentObject(obj["params"])
	lat, latOK := coordinate(params["latitude"], 90)
	lon, lonOK := coordinate(params["longitude"], 180)
	if !latOK || !lonOK {
		msg.Kind = LiveKindUnsupported
		msg.Unsupported = "location without coordinates"
		return
	}
	current := params["isUserLocation"]
	msg.Kind = LiveKindLocation
	msg.Location = &LiveLocation{
		Latitude: lat, Longitude: lon,
		Title: strings.TrimSpace(wireString(obj, "title")), Description: strings.TrimSpace(wireString(obj, "description")),
		Current: rawPresent(current) && !jsonFalsy(current) && wireID(current) != "0",
	}
}

func coordinate(raw json.RawMessage, limit float64) (float64, bool) {
	text, ok := jsonStringValue(raw)
	if !ok {
		text = string(raw)
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	return n, err == nil && !math.IsNaN(n) && math.Abs(n) <= limit
}
