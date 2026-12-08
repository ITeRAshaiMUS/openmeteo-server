// Package openmeteo is a thin client for the free Open-Meteo APIs (no API key needed), plus a
// process-wide rate budget shared by every caller (port of server/src/openMeteo.ts).
// Docs: https://open-meteo.com/en/docs
package openmeteo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	ForecastURL  = "https://api.open-meteo.com/v1/forecast"
	GeocodeURL   = "https://geocoding-api.open-meteo.com/v1/search"
	MarineURL    = "https://marine-api.open-meteo.com/v1/marine"
	NominatimURL = "https://nominatim.openstreetmap.org/reverse"

	// NominatimUserAgent: Nominatim's usage policy requires an identifying User-Agent.
	NominatimUserAgent = "open-meteo-collector/1.0 (local dev app)"

	// RateLimitMessage is the message of the RateLimitError thrown on HTTP 429.
	RateLimitMessage = "Open-Meteo rate limit reached, try again in a minute"

	requestTimeout   = 15 * time.Second
	nominatimTimeout = 8 * time.Second
)

// HourlyVars are the hourly variables collected for tracked locations (HOURLY_VARS).
var HourlyVars = []string{
	"temperature_2m",
	"apparent_temperature",
	"relative_humidity_2m",
	"precipitation",
	"wind_speed_10m",
	"wind_direction_10m",
	"weather_code",
}

// CurrentVars = HourlyVars + is_day.
var CurrentVars = append(append([]string{}, HourlyVars...), "is_day")

// HourlySeries is Open-Meteo's `hourly` block with timeformat=unixtime: time in unix seconds,
// one value (or null) per hour for each of HourlyVars.
type HourlySeries struct {
	Time                []float64  `json:"time"`
	Temperature2m       []*float64 `json:"temperature_2m"`
	ApparentTemperature []*float64 `json:"apparent_temperature"`
	RelativeHumidity2m  []*float64 `json:"relative_humidity_2m"`
	Precipitation       []*float64 `json:"precipitation"`
	WindSpeed10m        []*float64 `json:"wind_speed_10m"`
	WindDirection10m    []*float64 `json:"wind_direction_10m"`
	WeatherCode         []*float64 `json:"weather_code"`
}

// Var returns the series of one of HourlyVars by name (nil for an unknown name).
func (h *HourlySeries) Var(name string) []*float64 {
	switch name {
	case "temperature_2m":
		return h.Temperature2m
	case "apparent_temperature":
		return h.ApparentTemperature
	case "relative_humidity_2m":
		return h.RelativeHumidity2m
	case "precipitation":
		return h.Precipitation
	case "wind_speed_10m":
		return h.WindSpeed10m
	case "wind_direction_10m":
		return h.WindDirection10m
	case "weather_code":
		return h.WeatherCode
	}
	return nil
}

// --- Rate limiting --------------------------------------------------------
// Open-Meteo's free tier allows ~600 calls per minute (each location in a
// multi-location request counts as one). We track our own usage so bulk
// map-grid fetches can back off and leave room for user-facing calls.

const window = 60 * time.Second

type usageEntry struct {
	t time.Time
	n int
}

var budget struct {
	mu           sync.Mutex
	usage        []usageEntry
	blockedUntil time.Time
}

// now is replaceable in tests.
var now = time.Now

// NoteCalls records n Open-Meteo calls made now.
func NoteCalls(n int) {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	budget.usage = append(budget.usage, usageEntry{t: now(), n: n})
}

func callsLastMinuteLocked() int {
	cutoff := now().Add(-window)
	i := 0
	for i < len(budget.usage) && budget.usage[i].t.Before(cutoff) {
		i++
	}
	budget.usage = budget.usage[i:]
	sum := 0
	for _, u := range budget.usage {
		sum += u.n
	}
	return sum
}

// CallsLastMinute is the number of calls noted within the last minute.
func CallsLastMinute() int {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return callsLastMinuteLocked()
}

// MarkRateLimited starts a cool-down (one minute + 5 s) after a 429.
func MarkRateLimited() {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	budget.blockedUntil = now().Add(window + 5*time.Second)
}

// HasBudget is true if n more calls fit within limit calls per minute and we're not in a 429 cool-down.
func HasBudget(n, limit int) bool {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return !now().Before(budget.blockedUntil) && callsLastMinuteLocked()+n <= limit
}

// RateLimitError is returned when Open-Meteo answers 429 (check with errors.As or IsRateLimit).
type RateLimitError struct{ Msg string }

func (e *RateLimitError) Error() string { return e.Msg }

// NewRateLimitError builds a *RateLimitError with the given message (RateLimitMessage if empty).
func NewRateLimitError(msg string) *RateLimitError {
	if msg == "" {
		msg = RateLimitMessage
	}
	return &RateLimitError{Msg: msg}
}

// IsRateLimit reports whether err is (or wraps) a *RateLimitError.
func IsRateLimit(err error) bool {
	var rl *RateLimitError
	return errors.As(err, &rl)
}

// --- HTTP -----------------------------------------------------------------

var client = &http.Client{}

// GetJSON fetches u (counting one call against the budget, 15 s timeout) and decodes the JSON body
// into out. 429 → *RateLimitError (and a cool-down); other non-2xx → error with Open-Meteo's reason.
func GetJSON(ctx context.Context, u string, out any) error {
	NoteCalls(1)
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		MarkRateLimited()
		return NewRateLimitError(RateLimitMessage)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		body, _ := io.ReadAll(res.Body)
		return fmt.Errorf("Open-Meteo request failed (%d): %s", res.StatusCode, sliceUTF16(failureReason(body), 300))
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// failureReason mirrors `JSON.parse(text).reason ?? text`.
func failureReason(body []byte) string {
	reason := string(body)
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) == nil && parsed != nil {
		if r, ok := parsed["reason"]; ok && r != nil {
			if s, ok := r.(string); ok {
				return s
			}
			if b, err := json.Marshal(r); err == nil {
				return string(b)
			}
		}
	}
	return reason
}

// sliceUTF16 is String.prototype.slice(0, n): n UTF-16 code units.
func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i] // (JS could cut a surrogate pair in half; we keep whole characters)
		}
		units += w
	}
	return s
}

// num formats a coordinate like String(number) in JS.
func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func withQuery(base string, q url.Values) string { return base + "?" + q.Encode() }

// SearchPlaces proxies the Open-Meteo geocoding search; results are passed through as sent
// (id, name, latitude, longitude, country, country_code, admin1, timezone, population, ...). Never nil.
func SearchPlaces(ctx context.Context, name string, count int) ([]map[string]any, error) {
	q := url.Values{}
	q.Set("name", name)
	q.Set("count", strconv.Itoa(count))
	q.Set("language", "en")
	q.Set("format", "json")
	var data struct {
		Results []map[string]any `json:"results"`
	}
	if err := GetJSON(ctx, withQuery(GeocodeURL, q), &data); err != nil {
		return nil, err
	}
	if data.Results == nil {
		return []map[string]any{}, nil
	}
	return data.Results, nil
}

// FetchHourly fetches the hourly series (GMT, unix time) for one point.
func FetchHourly(ctx context.Context, latitude, longitude float64, pastDays, forecastDays int) (*HourlySeries, error) {
	q := url.Values{}
	q.Set("latitude", num(latitude))
	q.Set("longitude", num(longitude))
	q.Set("hourly", joinVars(HourlyVars))
	q.Set("past_days", strconv.Itoa(pastDays))
	q.Set("forecast_days", strconv.Itoa(forecastDays))
	q.Set("timeformat", "unixtime")
	q.Set("timezone", "GMT")
	var data struct {
		Hourly *HourlySeries `json:"hourly"`
	}
	if err := GetJSON(ctx, withQuery(ForecastURL, q), &data); err != nil {
		return nil, err
	}
	if data.Hourly == nil {
		return &HourlySeries{}, nil
	}
	return data.Hourly, nil
}

func joinVars(vars []string) string {
	out := ""
	for i, v := range vars {
		if i > 0 {
			out += ","
		}
		out += v
	}
	return out
}

// ISOString formats t like Date.prototype.toISOString (UTC, milliseconds, "Z").
func ISOString(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// FetchCurrent returns the live conditions at a point:
// {time: ISO string, timezone, <each current var>, units: {...}} (the `interval` field is dropped).
func FetchCurrent(ctx context.Context, latitude, longitude float64) (map[string]any, error) {
	q := url.Values{}
	q.Set("latitude", num(latitude))
	q.Set("longitude", num(longitude))
	q.Set("current", joinVars(CurrentVars))
	q.Set("timeformat", "unixtime")
	q.Set("timezone", "auto")
	var data struct {
		Timezone     any            `json:"timezone"`
		Current      map[string]any `json:"current"`
		CurrentUnits any            `json:"current_units"`
	}
	if err := GetJSON(ctx, withQuery(ForecastURL, q), &data); err != nil {
		return nil, err
	}
	if data.Current == nil {
		// TS would throw a TypeError destructuring undefined.
		return nil, errors.New("Open-Meteo response has no current conditions")
	}
	out := make(map[string]any, len(data.Current)+2)
	for k, v := range data.Current {
		if k == "time" || k == "interval" {
			continue
		}
		out[k] = v
	}
	tf, _ := data.Current["time"].(float64)
	out["time"] = ISOString(time.UnixMilli(int64(tf * 1000)))
	out["timezone"] = data.Timezone
	out["units"] = data.CurrentUnits
	return out, nil
}

// Waves are the current waves at a point.
type Waves struct {
	WaveHeight    float64 `json:"wave_height"`
	WaveDirection float64 `json:"wave_direction"`
	WavePeriod    float64 `json:"wave_period"`
}

// FetchCurrentWaves returns the current waves at a point, or nil on land / on error.
func FetchCurrentWaves(ctx context.Context, latitude, longitude float64) *Waves {
	q := url.Values{}
	q.Set("latitude", num(latitude))
	q.Set("longitude", num(longitude))
	q.Set("current", "wave_height,wave_direction,wave_period")
	var data struct {
		Current map[string]*float64 `json:"current"`
	}
	if err := GetJSON(ctx, withQuery(MarineURL, q), &data); err != nil {
		return nil
	}
	c := data.Current
	if c == nil || c["wave_height"] == nil || c["wave_direction"] == nil {
		return nil
	}
	w := &Waves{WaveHeight: *c["wave_height"], WaveDirection: *c["wave_direction"]}
	if p := c["wave_period"]; p != nil {
		w.WavePeriod = *p
	}
	return w
}

// Place is a best-effort place name; country/admin1 are omitted when unknown.
type Place struct {
	Name    string  `json:"name"`
	Country *string `json:"country,omitempty"`
	Admin1  *string `json:"admin1,omitempty"`
}

// ReverseGeocode names a coordinate using OpenStreetMap Nominatim (8 s timeout); nil when unknown or on error.
func ReverseGeocode(ctx context.Context, latitude, longitude float64) *Place {
	q := url.Values{}
	q.Set("lat", num(latitude))
	q.Set("lon", num(longitude))
	q.Set("format", "jsonv2")
	q.Set("zoom", "10")
	q.Set("accept-language", "en")
	ctx, cancel := context.WithTimeout(ctx, nominatimTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, withQuery(NominatimURL, q), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", NominatimUserAgent)
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil
	}
	var data struct {
		Name    any            `json:"name"`
		Address map[string]any `json:"address"`
	}
	if err := json.NewDecoder(res.Body).Decode(&data); err != nil {
		return nil
	}
	return placeFrom(data.Name, data.Address)
}

// placeFrom applies city ?? town ?? village ?? municipality ?? county ?? name; "" counts as no name.
func placeFrom(name any, a map[string]any) *Place {
	str := func(v any) *string {
		switch x := v.(type) {
		case nil:
			return nil
		case string:
			return &x
		default:
			s := fmt.Sprint(x)
			return &s
		}
	}
	pick := func(keys ...string) *string {
		for _, k := range keys {
			if v := a[k]; v != nil {
				return str(v)
			}
		}
		return nil
	}
	n := pick("city", "town", "village", "municipality", "county")
	if n == nil {
		n = str(name)
	}
	if n == nil || *n == "" {
		return nil
	}
	return &Place{Name: *n, Country: pick("country"), Admin1: pick("state", "region")}
}
