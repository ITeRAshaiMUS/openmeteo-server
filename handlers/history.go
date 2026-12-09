package handlers

// Historical weather for the timeline's calendar (port of server/src/history.ts).
//
// Picking a date collects hourly readings for every tracked location for a
// window around it and stores them in weather_readings (the same table the
// regular collector writes), so revisiting a date is served from PostgreSQL.
//
// Sources:
//   - Archive API (ERA5 reanalysis): 1940 until about a week ago.
//   - Forecast API with start/end dates: roughly the last 3 months up to 15 days ahead,
//     used for the most recent week (the archive lags a few days behind).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"openmeteo-server/internal/collector"
	"openmeteo-server/internal/openmeteo"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// history.ts:20-26
const (
	historyArchiveURL = "https://archive-api.open-meteo.com/v1/archive"
	historyEarliest   = "1940-01-01"
	// Days the archive is used for (older than this many days ago).
	historyRecentDays   = 7
	historyMaxAheadDays = 15
	historyTimeout      = 30 * time.Second
	dayLayout           = "2006-01-02"
)

var dayRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// ---------- Date helpers (history.ts:28-30) ----------

// isoDay = iso(d): "YYYY-MM-DD" in UTC.
func isoDay(t time.Time) string { return t.UTC().Format(dayLayout) }

// addDays = addDays(s, n). s must already be a valid "YYYY-MM-DD".
func addDays(s string, n int) string {
	t, _ := time.Parse(dayLayout, s)
	return isoDay(t.AddDate(0, 0, n))
}

// ---------- Router ----------

type historys struct {
	db *pgxpool.Pool
}

func HistoryRouter(db *pgxpool.Pool) http.Handler {
	h := &historys{db: db}
	mux := http.NewServeMux()

	// Collecting fetches Open-Meteo and writes weather_readings: the collector does it (MODE=backend proxies).
	mux.HandleFunc("POST /{$}", proxiedToCollectorAt("/history", h.create))
	mux.HandleFunc("GET /days", handle(h.days))
	return mux
}

// ---------- Open-Meteo (history.ts:32-66) ----------

// fetchRange fetches hourly readings for several locations in one request.
// The result has one series per location, in the same order.
func fetchRange(ctx context.Context, base string, locations []collector.Location, start, end string) ([]*openmeteo.HourlySeries, error) {
	lats := make([]string, len(locations))
	lons := make([]string, len(locations))
	for i, l := range locations {
		lats[i] = strconv.FormatFloat(l.Latitude, 'f', -1, 64)
		lons[i] = strconv.FormatFloat(l.Longitude, 'f', -1, 64)
	}
	q := url.Values{}
	q.Set("latitude", strings.Join(lats, ","))
	q.Set("longitude", strings.Join(lons, ","))
	q.Set("start_date", start)
	q.Set("end_date", end)
	q.Set("hourly", strings.Join(openmeteo.HourlyVars, ","))
	q.Set("timezone", "GMT")
	q.Set("timeformat", "unixtime")

	openmeteo.NoteCalls(len(locations))
	ctx, cancel := context.WithTimeout(ctx, historyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusTooManyRequests {
		openmeteo.MarkRateLimited()
		return nil, openmeteo.NewRateLimitError("Open-Meteo rate limit reached, try again in a minute")
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		// reason = JSON.parse(text).reason ?? text
		reason := string(body)
		var parsed struct {
			Reason *string `json:"reason"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.Reason != nil {
			reason = *parsed.Reason
		}
		if len(reason) > 200 {
			reason = reason[:200]
		}
		return nil, fmt.Errorf("Open-Meteo history request failed (%d): %s", res.StatusCode, reason)
	}

	// One location: a single object. Several: an array of them.
	type result struct {
		Hourly *openmeteo.HourlySeries `json:"hourly"`
	}
	var results []result
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &results); err != nil {
			return nil, err
		}
	} else {
		var one result
		if err := json.Unmarshal(trimmed, &one); err != nil {
			return nil, err
		}
		results = []result{one}
	}
	series := make([]*openmeteo.HourlySeries, len(results))
	for i, r := range results {
		series[i] = r.Hourly
	}
	return series, nil
}

// ---------- DB ----------

// coverage: number of readings each location already has in [start, end] (whole UTC days).
// history.ts:69-77
func (history *historys) coverage(ctx context.Context, start, end string) (map[int]int, error) {
	rows, err := history.db.Query(ctx,
		`SELECT location_id, COUNT(*)::int AS n FROM weather_readings
		 WHERE time >= $1::date AND time < ($2::date + 1)
		 GROUP BY location_id`,
		start, end,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	have := map[int]int{}
	for rows.Next() {
		var id, n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		have[id] = n
	}
	return have, rows.Err()
}

type historyOutput struct {
	Start     string `json:"start"`
	End       string `json:"end"`
	Fetched   int64  `json:"fetched"`
	FromCache bool   `json:"fromCache"`
}

// collectHistory makes sure every tracked location has hourly readings for
// [date - before, date + after]. Fetched 0 = everything was already stored.
// history.ts:83-119
func (history *historys) collectHistory(ctx context.Context, date string, before, after int) (historyOutput, error) {
	today := isoDay(time.Now())
	start := addDays(date, -before)
	end := addDays(date, after)
	if start < historyEarliest {
		start = historyEarliest
	}
	latest := addDays(today, historyMaxAheadDays)
	if end > latest {
		end = latest
	}
	if start > end {
		return historyOutput{}, badRequest("Pick a date between %s and %s", historyEarliest, latest)
	}

	rows, err := history.db.Query(ctx, `SELECT * FROM locations ORDER BY id`)
	if err != nil {
		return historyOutput{}, err
	}
	locations, err := collector.ScanLocations(rows)
	if err != nil {
		return historyOutput{}, err
	}
	if len(locations) == 0 {
		return historyOutput{Start: start, End: end, FromCache: true}, nil
	}

	// Skip locations that already have (nearly) every hour of the window.
	s, _ := time.Parse(dayLayout, start)
	e, _ := time.Parse(dayLayout, end)
	expected := (int(math.Round(e.Sub(s).Hours()/24)) + 1) * 24
	have, err := history.coverage(ctx, start, end)
	if err != nil {
		return historyOutput{}, err
	}
	var missing []collector.Location
	for _, l := range locations {
		if float64(have[l.ID]) < float64(expected)*0.95 {
			missing = append(missing, l)
		}
	}
	if len(missing) == 0 {
		return historyOutput{Start: start, End: end, FromCache: true}, nil
	}

	// Older part from the archive, the most recent week from the forecast API.
	recentFrom := addDays(today, -historyRecentDays)
	type part struct{ url, start, end string }
	var parts []part
	if start < recentFrom {
		partEnd := end
		if end >= recentFrom {
			partEnd = addDays(recentFrom, -1)
		}
		parts = append(parts, part{historyArchiveURL, start, partEnd})
	}
	if end >= recentFrom {
		partStart := recentFrom
		if start > recentFrom {
			partStart = start
		}
		parts = append(parts, part{openmeteo.ForecastURL, partStart, end})
	}

	var fetched int64
	for _, p := range parts {
		series, err := fetchRange(ctx, p.url, missing, p.start, p.end)
		if err != nil {
			return historyOutput{}, err
		}
		for i, loc := range missing {
			if i >= len(series) || series[i] == nil || len(series[i].Time) == 0 {
				continue
			}
			n, err := collector.UpsertHourly(ctx, history.db, loc.ID, series[i])
			if err != nil {
				return historyOutput{}, err
			}
			fetched += n
		}
	}
	return historyOutput{Start: start, End: end, Fetched: fetched, FromCache: false}, nil
}

// ---------- Handlers ----------

type historysInput struct {
	Date   *string `json:"date"`
	Before any     `json:"before"` // the client sends numbers
	After  any     `json:"after"`
}

// POST /history  { date: "YYYY-MM-DD", before?: 0-7, after?: 0-7 }
// history.ts:122-129
func (history *historys) create(w http.ResponseWriter, r *http.Request) error {
	var input historysInput
	if err := decodeBody(r, &input); err != nil {
		return err
	}
	date := ""
	if input.Date != nil {
		date = *input.Date
	}
	if !dayRE.MatchString(date) {
		return badRequest("date must be YYYY-MM-DD")
	}
	if _, err := time.Parse(dayLayout, date); err != nil {
		return badRequest("date must be YYYY-MM-DD")
	}

	before := toIntAny(input.Before, 3, 0, 7)
	after := toIntAny(input.After, 3, 0, 7)

	out, err := history.collectHistory(r.Context(), date, before, after)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

type historyDay struct {
	Day string `json:"day"`
	N   int    `json:"n"`
}

// GET /history/days?from=YYYY-MM-DD&to=YYYY-MM-DD&tz=Asia/Jakarta
// Days (in the viewer's time zone) that have stored readings, for marking the calendar.
// history.ts:133-153
func (history *historys) days(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	from := q.Get("from")
	to := q.Get("to")
	if !dayRE.MatchString(from) || !dayRE.MatchString(to) {
		return badRequest("from and to must be YYYY-MM-DD")
	}
	tz := "UTC"
	if q.Has("tz") {
		tz = q.Get("tz")
	}

	rows, err := history.db.Query(r.Context(),
		`SELECT to_char(time AT TIME ZONE $3, 'YYYY-MM-DD') AS day, COUNT(*)::int AS n
		 FROM weather_readings
		 WHERE time >= ($1::date - 1) AND time < ($2::date + 2)
		 GROUP BY day ORDER BY day`,
		from, to, tz,
	)
	if err == nil {
		var list []historyDay
		list, err = pgx.CollectRows(rows, pgx.RowToStructByPos[historyDay])
		if err == nil {
			out := []historyDay{}
			for _, d := range list {
				if d.Day >= from && d.Day <= to {
					out = append(out, d)
				}
			}
			writeJSON(w, http.StatusOK, out)
			return nil
		}
	}
	if strings.Contains(strings.ToLower(err.Error()), "time zone") {
		return badRequest("Unknown time zone")
	}
	return err
}
