package ais

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Stream speaks the aisstream.io WebSocket protocol. aisstream.io itself closes on 31 Dec 2026;
// AIS_URL points this at another service with the same protocol.
type Stream struct {
	URL    string
	APIKey string
	BBox   [4]float64 // south, west, north, east
}

const (
	dialTimeout = 20 * time.Second
	// silence: without any message for this long the connection is considered dead.
	silence = 5 * time.Minute
)

func (s *Stream) Name() string { return "aisstream" }

func (s *Stream) Run(ctx context.Context, deliver func(any)) error {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, s.URL, &websocket.DialOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	sub, err := json.Marshal(map[string]any{
		"APIKey":             s.APIKey,
		"BoundingBoxes":      [][][2]float64{{{s.BBox[0], s.BBox[1]}, {s.BBox[2], s.BBox[3]}}},
		"FilterMessageTypes": []string{"PositionReport", "StandardClassBPositionReport", "ShipStaticData"},
	})
	if err != nil {
		return err
	}
	if err := conn.Write(dctx, websocket.MessageText, sub); err != nil {
		return err
	}
	for {
		rctx, cancel := context.WithTimeout(ctx, silence)
		_, data, err := conn.Read(rctx)
		cancel()
		if err != nil {
			return err
		}
		msg, err := parse(data, time.Now().UTC())
		if err != nil {
			return err
		}
		if msg != nil {
			deliver(msg)
		}
	}
}

// parse reads one message: a Position, a Vessel, or nil for anything else (other types, bad
// MMSI, no position). An error means the service refused us.
func parse(data []byte, now time.Time) (any, error) {
	var env struct {
		MessageType string
		MetaData    struct {
			TimeUTC string `json:"time_utc"`
		}
		Message map[string]json.RawMessage
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &env) != nil {
		return nil, nil
	}
	if env.Error != "" {
		return nil, fmt.Errorf("service error: %s", env.Error)
	}
	raw := env.Message[env.MessageType]
	if raw == nil {
		return nil, nil
	}
	switch env.MessageType {
	case "PositionReport", "StandardClassBPositionReport":
		var m struct {
			UserID                        int32
			Latitude, Longitude, Sog, Cog *float64
			TrueHeading                   *float64
			NavigationalStatus            *int16
		}
		if json.Unmarshal(raw, &m) != nil || !validMMSI(m.UserID) || m.Latitude == nil || m.Longitude == nil {
			return nil, nil
		}
		lat, lon := *m.Latitude, *m.Longitude
		if !(lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180) || (lat == 0 && lon == 0) {
			return nil, nil // 91 / 181 = not available
		}
		p := Position{MMSI: m.UserID, Time: messageTime(env.MetaData.TimeUTC, now), Lat: lat, Lon: lon,
			SOG: below(m.Sog, 102.3), COG: below(m.Cog, 360), Heading: below(m.TrueHeading, 360)}
		if n := m.NavigationalStatus; n != nil && *n >= 0 && *n < 15 { // 15 = not defined
			p.NavStatus = n
		}
		return p, nil
	case "ShipStaticData":
		var m struct {
			UserID, ImoNumber           int32
			Name, CallSign, Destination string
			Type                        int16
			MaximumStaticDraught        float64
			Dimension                   struct{ A, B, C, D float64 }
			Eta                         struct{ Month, Day, Hour, Minute int }
		}
		if json.Unmarshal(raw, &m) != nil || !validMMSI(m.UserID) {
			return nil, nil
		}
		v := Vessel{MMSI: m.UserID, IMO: m.ImoNumber, Name: text(m.Name), CallSign: text(m.CallSign), ShipType: m.Type,
			Length: m.Dimension.A + m.Dimension.B, Beam: m.Dimension.C + m.Dimension.D,
			Draught: m.MaximumStaticDraught, Destination: text(m.Destination)}
		if e := m.Eta; e.Month >= 1 && e.Month <= 12 && e.Day >= 1 && e.Day <= 31 && e.Hour < 24 && e.Minute < 60 {
			v.ETA = fmt.Sprintf("%02d-%02d %02d:%02d", e.Month, e.Day, e.Hour, e.Minute)
		}
		return v, nil
	}
	return nil, nil
}

func validMMSI(n int32) bool { return n >= 100_000_000 && n <= 999_999_999 }

// below keeps v unless it is the "not available" value limit (or above, or negative).
func below(v *float64, limit float64) *float64 {
	if v == nil || *v < 0 || *v >= limit {
		return nil
	}
	return v
}

// text cleans an AIS string ("@" and spaces are padding).
func text(s string) string { return strings.TrimSpace(strings.Trim(s, "@ ")) }

// messageTime is the service's time of the message, or now when it is missing, unreadable or wrong.
func messageTime(s string, now time.Time) time.Time {
	// e.g. "2026-12-11 03:04:05.678901234 +0000 UTC"
	t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", s)
	if err != nil || t.After(now.Add(5*time.Minute)) || t.Before(now.Add(-24*time.Hour)) {
		return now
	}
	return t.UTC()
}
