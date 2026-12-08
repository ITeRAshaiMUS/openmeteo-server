// Package ports imports Indonesian ports and anchorages from Global Fishing Watch as geofences, each
// tagged with its UN/LOCODE and World Port Index entry where one matches (port of
// server/src/ports/sources.ts and server/src/ports/import.ts).
package ports

// Readers for the port data files: Global Fishing Watch anchorages, the NGA World Port Index (Pub 150)
// and the UN/LOCODE code list. Column names are matched loosely so the different releases all work.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"openmeteo-server/internal/geo"
)

var normKeyRE = regexp.MustCompile(`[^a-z0-9]`)

// NormKey keeps lowercase letters and digits only: "Channel Depth (m)" → "channeldepthm",
// "unloCode" → "unlocode".
func NormKey(k string) string { return normKeyRE.ReplaceAllString(strings.ToLower(k), "") }

// ParseCSV is the TS minimal CSV parser (quoted fields, "" escapes, CRLF, a leading BOM dropped):
// rows as records keyed by the trimmed header, values trimmed. A quote anywhere in a field toggles
// quoting, as in the TS (stricter parsers such as encoding/csv would reject or keep such quotes).
func ParseCSV(text string) []Record {
	s := strings.TrimPrefix(text, "\ufeff")
	var rows [][]string
	var row []string
	var field strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quoted {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					field.WriteByte('"')
					i++
				} else {
					quoted = false
				}
			} else {
				field.WriteByte(c)
			}
		} else if c == '"' {
			quoted = true
		} else if c == ',' {
			row = append(row, field.String())
			field.Reset()
		} else if c == '\n' || c == '\r' {
			if c == '\r' && i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			row = append(row, field.String())
			rows = append(rows, row)
			row = nil
			field.Reset()
		} else {
			field.WriteByte(c)
		}
	}
	if field.Len() > 0 || len(row) > 0 {
		row = append(row, field.String())
		rows = append(rows, row)
	}
	var kept [][]string
	for _, r := range rows {
		if len(r) > 1 || r[0] != "" {
			kept = append(kept, r)
		}
	}
	if len(kept) == 0 {
		return []Record{}
	}
	header, body := kept[0], kept[1:]
	out := make([]Record, 0, len(body))
	for _, r := range body {
		rec := Record{}
		for i, h := range header {
			v := ""
			if i < len(r) {
				v = r[i]
			}
			rec.set(jsTrim(h), jsTrim(v))
		}
		out = append(out, rec)
	}
	return out
}

// picker looks a value up by any of several column names (compared with NormKey). A missing, null
// or "" value counts as absent (nil).
func picker(rec Record) func(names ...string) any {
	byKey := make(map[string]any, len(rec))
	for _, f := range rec {
		byKey[NormKey(f.Key)] = f.Value
	}
	return func(names ...string) any {
		for _, n := range names {
			v, ok := byKey[NormKey(n)]
			if ok && v != nil && v != "" {
				return v
			}
		}
		return nil
	}
}

// num is the TS num(): numbers as they are, strings with a decimal comma accepted, else null.
func num(v any) *float64 {
	if v == nil || v == "" {
		return nil
	}
	var n float64
	if f, ok := v.(float64); ok {
		n = f
	} else {
		n = jsNumber(strings.Replace(jsString(v), ",", ".", 1))
	}
	if !finite(n) {
		return nil
	}
	return &n
}

// strOrNil is `(get(...) as string) ?? null`.
func strOrNil(v any) *string {
	if v == nil {
		return nil
	}
	s := jsString(v)
	return &s
}

var coordRE = regexp.MustCompile(`(?i)^(-?\d+(?:\.\d+)?)[°` + jsSpace + `:-]*(\d+(?:\.\d+)?)?['′` + jsSpace + `:-]*(\d+(?:\.\d+)?)?["″]?[` + jsSpace + `]*([NSEW])?$`)

// ParseCoord reads decimal degrees, or degrees-minutes(-seconds) like 6°06'S / 6-06S / 106 49.5E.
func ParseCoord(v any) *float64 {
	if n := num(v); n != nil {
		return n
	}
	s, ok := v.(string)
	if !ok {
		return nil
	}
	m := coordRE.FindStringSubmatch(jsTrim(s))
	if m == nil {
		return nil
	}
	d := jsNumber(m[1]) + jsNumber(m[2])/60 + jsNumber(m[3])/3600
	if strings.ContainsAny(m[4], "SWsw") {
		d = -d
	}
	return &d
}

// --- Global Fishing Watch anchorages -----------------------------------------

// GfwAnchorage is one anchorage cell (S2 level 14, about 0.5 km across) from the GFW named
// anchorages dataset.
type GfwAnchorage struct {
	S2ID              string   `json:"s2id"`
	Lat               float64  `json:"lat"`
	Lon               float64  `json:"lon"`
	Label             string   `json:"label"`
	Sublabel          string   `json:"sublabel"`
	ISO3              string   `json:"iso3"`
	LabelSource       *string  `json:"labelSource"`
	TotalVisits       *float64 `json:"totalVisits"`
	DriftRadius       *float64 `json:"driftRadius"`
	TopDestination    *string  `json:"topDestination"`
	UniqueVessels     *float64 `json:"uniqueVessels"`
	StationaryVessels *float64 `json:"stationaryVessels"`
}

// ParseGfw reads a GFW anchorages CSV: the full named anchorages download (s2id, lat, lon, label,
// sublabel, iso3, ...) or the public anchorage_overrides list (latitude/longitude instead of lat/lon).
// Rows of other countries than iso3 are skipped ("" keeps every row).
func ParseGfw(text, iso3 string) []GfwAnchorage {
	out := []GfwAnchorage{}
	for _, r := range ParseCSV(text) {
		get := picker(r)
		country := ""
		if v := get("iso3", "country", "eez_iso3"); v != nil {
			country = jsUpper(jsString(v))
		}
		if iso3 != "" && country != "" && country != iso3 {
			continue
		}
		lat := num(get("lat", "latitude"))
		lon := num(get("lon", "longitude"))
		label := ""
		if v := get("label", "port_name", "name"); v != nil {
			label = jsTrim(jsString(v))
		}
		if lat == nil || lon == nil || label == "" {
			continue
		}
		s2id := geo.ToFixedString(*lat, 5) + "," + geo.ToFixedString(*lon, 5)
		if v := get("s2id", "s2_id", "anchorage_id"); v != nil {
			s2id = jsString(v)
		}
		sub := ""
		if v := get("sublabel"); v != nil {
			sub = jsTrim(jsString(v))
		}
		c := country
		if c == "" {
			c = iso3
		}
		out = append(out, GfwAnchorage{
			S2ID:              s2id,
			Lat:               *lat,
			Lon:               *lon,
			Label:             label,
			Sublabel:          sub,
			ISO3:              c,
			LabelSource:       strOrNil(get("label_source")),
			TotalVisits:       num(get("total_visits")),
			DriftRadius:       num(get("drift_radius")),
			TopDestination:    strOrNil(get("top_destination")),
			UniqueVessels:     num(get("unique_total_ssvid")),
			StationaryVessels: num(get("unique_stationary_ssvid")),
		})
	}
	return out
}

// --- World Port Index (NGA Pub 150) ------------------------------------------

// WpiPort is one World Port Index entry. It is also the JSON saved in wpi_ports.data.
type WpiPort struct {
	Number  *float64 `json:"number"`
	Name    string   `json:"name"`
	AltName any      `json:"altName"` // as published (normally a string), or null
	Locode  *string  `json:"locode"`  // "IDJKT"
	Lat     float64  `json:"lat"`
	Lon     float64  `json:"lon"`
	// Every non-empty field of the record, as published.
	Raw Record `json:"raw"`
}

// WpiURL is NGA's World Port Index API.
const WpiURL = "https://msi.nga.mil/api/publications/world-port-index?output=json"

var locodeRE = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{3}$`)
var nonAlnumUpperRE = regexp.MustCompile(`[^A-Z0-9]`)

// NormLocode normalises "ID JKT" / "IDJKT" / "id-jkt" to "IDJKT" (nil when it isn't a code).
func NormLocode(v any) *string {
	s := ""
	if v != nil {
		s = jsString(v)
	}
	s = nonAlnumUpperRE.ReplaceAllString(jsUpper(s), "")
	if !locodeRE.MatchString(s) {
		return nil
	}
	return &s
}

func toWpi(rec Record) *WpiPort {
	get := picker(rec)
	lat := ParseCoord(get("latitude", "ycoord", "lat", "latitudedecimal"))
	lon := ParseCoord(get("longitude", "xcoord", "lon", "longitudedecimal"))
	name := ""
	if v := get("main port name", "portname", "port_name", "name"); v != nil {
		name = jsTrim(jsString(v))
	}
	if lat == nil || lon == nil || name == "" {
		return nil
	}
	raw := Record{}
	for _, f := range rec {
		if f.Value != nil && !blank(f.Value) {
			raw = append(raw, f)
		}
	}
	return &WpiPort{
		Number:  num(get("world port index number", "portnumber", "index_no", "indexno", "wpinumber")),
		Name:    name,
		AltName: get("alternate port name", "alternatename", "alternateportname"),
		Locode:  NormLocode(get("un/locode", "unlocode", "locode")),
		Lat:     *lat,
		Lon:     *lon,
		Raw:     raw,
	}
}

// altName is the alternate name as text ("" when there is none).
func (p WpiPort) altName() string {
	if p.AltName == nil {
		return ""
	}
	return jsString(p.AltName)
}

// isIndonesia: country code, UN/LOCODE prefix, or (when neither is given) the coordinates.
func isIndonesia(p WpiPort) bool {
	get := picker(p.Raw)
	c := ""
	if v := get("country code", "countrycode", "country"); v != nil {
		c = jsUpper(jsTrim(jsString(v)))
	}
	if c != "" {
		return c == "ID" || c == "IDN" || c == "INDONESIA"
	}
	if p.Locode != nil {
		return strings.HasPrefix(*p.Locode, "ID")
	}
	return p.Lon > 94 && p.Lon < 142 && p.Lat > -11.5 && p.Lat < 7
}

// ParseWpi reads World Port Index data (CSV, or JSON as served by msi.nga.mil: an array, or an
// object with ports / data / GeoJSON features) and keeps the Indonesian ports.
func ParseWpi(text string) ([]WpiPort, error) {
	t := strings.TrimLeftFunc(text, isJSSpace)
	var records []Record
	switch {
	case strings.HasPrefix(t, "[") || strings.HasPrefix(t, "{"):
		var err error
		if records, err = wpiJSONRecords([]byte(t)); err != nil {
			return nil, err
		}
	case strings.HasPrefix(t, "<"):
		return nil, errors.New("got a web page instead of port data")
	default:
		records = ParseCSV(text)
	}
	ports := []WpiPort{}
	for _, rec := range records {
		if p := toWpi(rec); p != nil && isIndonesia(*p) {
			ports = append(ports, *p)
		}
	}
	return ports, nil
}

func wpiJSONRecords(data []byte) ([]Record, error) {
	var top any
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, err
	}
	list := func(raw json.RawMessage) ([]Record, error) {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		out := make([]Record, 0, len(items))
		for _, it := range items {
			var r Record
			if err := json.Unmarshal(it, &r); err != nil {
				continue // not an object
			}
			out = append(out, r)
		}
		return out, nil
	}
	if _, ok := top.([]any); ok {
		return list(data)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	present := func(k string) bool {
		v, ok := obj[k]
		return ok && string(bytes.TrimSpace(v)) != "null"
	}
	switch {
	case present("ports"):
		return list(obj["ports"])
	case present("data"):
		return list(obj["data"])
	case present("features"):
		var feats []struct {
			Properties json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(obj["features"], &feats); err != nil {
			return nil, err
		}
		out := make([]Record, 0, len(feats))
		for _, f := range feats {
			var r Record
			if err := json.Unmarshal(f.Properties, &r); err != nil {
				continue
			}
			out = append(out, r)
		}
		return out, nil
	}
	return []Record{}, nil
}

// ReadWpi reads the WPI from a file (CSV or JSON as downloaded from msi.nga.mil) or, when file is
// "", from NGA's API (90 s timeout). It returns the Indonesian ports and where they came from; on
// failure ports is nil and err carries the reason (source is then the file or the URL).
func ReadWpi(ctx context.Context, file string, client *http.Client) (ports []WpiPort, source string, err error) {
	source = WpiURL
	if file != "" {
		source = file
	}
	var text []byte
	if file != "" {
		text, err = os.ReadFile(file)
	} else {
		text, err = downloadWpi(ctx, client)
	}
	if err == nil {
		ports, err = ParseWpi(string(text))
	}
	if err != nil {
		return nil, source, err
	}
	return ports, source, nil
}

func downloadWpi(ctx context.Context, client *http.Client) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, WpiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("The operation was aborted due to timeout")
		}
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("NGA answered %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	return io.ReadAll(res.Body)
}

// --- UN/LOCODE -----------------------------------------------------------------

// Locode is one UN/LOCODE entry.
type Locode struct {
	Code        string   `json:"code"` // "IDJKT"
	Name        string   `json:"name"`
	Subdivision *string  `json:"subdivision"`
	Lat         *float64 `json:"lat"`
	Lon         *float64 `json:"lon"`
	// Function code has a 1 in the first position: a port.
	IsPort    bool   `json:"isPort"`
	Functions string `json:"functions"`
}

var locodeCoordRE = regexp.MustCompile(`^(\d{2})(\d{2})([NS])[` + jsSpace + `]+(\d{3})(\d{2})([EW])$`)

// locodeCoords reads "0608S 10650E" → -6.133, 106.833.
func locodeCoords(s string) (lat, lon float64, ok bool) {
	m := locodeCoordRE.FindStringSubmatch(jsTrim(s))
	if m == nil {
		return 0, 0, false
	}
	lat = jsNumber(m[1]) + jsNumber(m[2])/60
	if m[3] == "S" {
		lat *= -1
	}
	lon = jsNumber(m[4]) + jsNumber(m[5])/60
	if m[6] == "W" {
		lon *= -1
	}
	return lat, lon, true
}

// ParseLocodes reads a UN/LOCODE code list CSV (UNECE layout: Country, Location, Name, ...,
// Function, ..., Coordinates), keeping the entries of one country.
func ParseLocodes(text, country string) []Locode {
	out := []Locode{}
	str := func(v any) string {
		if v == nil {
			return ""
		}
		return jsString(v)
	}
	for _, r := range ParseCSV(text) {
		get := picker(r)
		if jsUpper(str(get("country"))) != country {
			continue
		}
		if str(get("change")) == "X" {
			continue // marked for deletion
		}
		fn := str(get("function"))
		l := Locode{
			Code:        country + str(get("location")),
			Name:        str(get("namewodiacritics", "name")),
			Subdivision: strOrNil(get("subdivision")),
			IsPort:      strings.HasPrefix(fn, "1"),
			Functions:   fn,
		}
		if lat, lon, ok := locodeCoords(str(get("coordinates"))); ok {
			l.Lat, l.Lon = &lat, &lon
		}
		out = append(out, l)
	}
	return out
}
