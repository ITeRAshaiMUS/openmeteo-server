package positions

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// object decodes a JSON object; nil for anything else.
func object(data []byte) map[string]any {
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return m
}

func number(v any) *float64 {
	if f, ok := v.(float64); ok {
		return &f
	}
	return nil
}

// parseGPS reads a gps section by field name. fetched stands in when RAMUS gives no createdAt.
func parseGPS(ts time.Time, data []byte, fetched time.Time) (Point, error) {
	m := object(data)
	if m == nil {
		return Point{}, errors.New("not an object")
	}
	lat, lon := number(m["latitude"]), number(m["longitude"])
	if lat == nil || lon == nil {
		return Point{}, errors.New("latitude/longitude missing or not a number")
	}
	p := Point{Time: ts, Received: fetched, Lat: *lat, Lon: *lon, SOG: number(m["speed"]), Heading: number(m["heading"])}
	if s, ok := m["createdAt"].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			p.Received = t
		}
	}
	return p, nil
}

// parseRPM is the highest rpm of the main engines (port, starboard, center), nil when none has one.
func parseRPM(data []byte) *float64 {
	var top *float64
	for _, v := range object(data) {
		engine, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if f := number(engine["rpm"]); f != nil && (top == nil || *f > *top) {
			top = f
		}
	}
	return top
}

// parseFuelRate adds up volumeFlowrate of the flowmeters (portIn, starboardIn, ...), counting
// return lines (...Out) as negative; nil when none has one.
func parseFuelRate(data []byte) *float64 {
	var sum *float64
	for k, v := range object(data) {
		meter, ok := v.(map[string]any)
		if !ok {
			continue
		}
		f := number(meter["volumeFlowrate"])
		if f == nil {
			continue
		}
		if sum == nil {
			sum = new(float64)
		}
		if strings.HasSuffix(k, "Out") {
			*sum -= *f
		} else {
			*sum += *f
		}
	}
	return sum
}
