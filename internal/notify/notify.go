// Package notify is the checker of notifications.ts: it turns new CAP alerts (in geofences / over
// tracked cities) and alert-rule hits (cities, zones, ships) into notifications for the bell. Storage
// shared with other packages (inserting, claim-once markers, settings) lives in internal/notify/store.
package notify

import (
	"context"
	"log"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/alertsrc"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify/store"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/zone"
)

// SeverityColors is SEVERITY_COLORS (CAP severity → notification colour).
var SeverityColors = map[string]string{
	"Extreme":  "#b91c1c",
	"Severe":   "#ea580c",
	"Moderate": "#eab308",
	"Minor":    "#3b82f6",
}

func sevColor(s *string) string {
	if s != nil {
		if c, ok := SeverityColors[*s]; ok {
			return c
		}
	}
	return "#64748b"
}

// Metric is a METRICS entry (city rules).
type Metric struct {
	Label string `json:"label"`
	Unit  string `json:"unit"`
}

// Metrics is METRICS: what city rules can check (weather_readings columns, plus thunderstorm).
var Metrics = map[string]Metric{
	"temperature_2m":       {Label: "Temperature", Unit: "°C"},
	"apparent_temperature": {Label: "Feels like", Unit: "°C"},
	"wind_speed_10m":       {Label: "Wind", Unit: "km/h"},
	"precipitation":        {Label: "Rain", Unit: "mm/h"},
	"relative_humidity_2m": {Label: "Humidity", Unit: "%"},
	"thunderstorm":         {Label: "Thunderstorm", Unit: ""},
}

// MetricOrder is Object.keys(METRICS).
var MetricOrder = []string{"temperature_2m", "apparent_temperature", "wind_speed_10m", "precipitation",
	"relative_humidity_2m", "thunderstorm"}

// metricInfo looks a metric up in the table of a rule scope.
func metricInfo(scope, metric string) (label, unit string, ok bool) {
	switch scope {
	case "zones":
		m, ok := zone.Metrics[metric]
		return m.Label, m.Unit, ok
	case "assets":
		m, ok := ramus.AssetMetrics[metric]
		return m.Label, m.Unit, ok
	}
	m, ok := Metrics[metric]
	return m.Label, m.Unit, ok
}

// DescribeRule describes a rule's condition, e.g. "Wind ≥ 40 km/h".
func DescribeRule(scope, metric, op string, threshold float64) string {
	label, unit, ok := metricInfo(scope, metric)
	if metric == "thunderstorm" {
		return "Thunderstorm"
	}
	if !ok {
		label = metric
	}
	s := label + " " + opSign(op) + " " + jsNum(threshold)
	if unit != "" {
		s += " " + unit
	}
	return s
}

func strp(s string) *string { return &s }

func alertLine(a geofence.ActiveAlert) string {
	s := "Alert"
	if a.Event != nil {
		s = *a.Event
	} else if a.Headline != nil {
		s = *a.Headline
	}
	if a.SenderName != nil && *a.SenderName != "" {
		s += " (" + *a.SenderName + ")"
	}
	return s
}

func alertLines(list []geofence.ActiveAlert) string {
	parts := make([]string, 0, 5)
	for i, a := range list {
		if i == 5 {
			break
		}
		parts = append(parts, alertLine(a))
	}
	return strings.Join(parts, " · ")
}

// --- Checker -------------------------------------------------------------------------------------

func checkCap(ctx context.Context, db *pgxpool.Pool, settings store.Settings) (int, error) {
	alerts, err := geofence.LoadActiveAlerts(ctx, db, time.Now())
	if err != nil {
		return 0, err
	}
	made := 0

	// New alerts overlapping geofences (zones with notifications on).
	fences, err := geofence.Query(ctx, db, `WHERE notify AND listed`)
	if err != nil {
		return made, err
	}
	for _, f := range fences {
		inside := geofence.AlertsInFence(f.ToShape(), alerts)
		key := func(a geofence.ActiveAlert) string {
			return "fence:" + jsNum(float64(f.ID)) + ":alert:" + jsNum(float64(a.ID))
		}
		keys := make([]string, len(inside))
		for i, a := range inside {
			keys[i] = key(a)
		}
		fresh, err := store.ClaimNew(ctx, db, keys)
		if err != nil {
			return made, err
		}
		var list []geofence.ActiveAlert
		for _, a := range inside {
			if fresh[key(a)] {
				list = append(list, a)
			}
		}
		if len(list) == 0 {
			continue
		}
		top := list[0]
		var title string
		if len(list) == 1 {
			sev := "New"
			if top.Severity != nil {
				sev = *top.Severity
			}
			title = sev + " alert in “" + f.Name + "”"
		} else {
			title = jsNum(float64(len(list))) + " new alerts in “" + f.Name + "”"
		}
		// Circle: its centre. Polygon: the average of its corners.
		c := geo.FenceCentre(f.ToShape())
		id := f.ID
		if err := store.InsertNotification(ctx, db, store.NewNotification{
			Kind:     "cap-fence",
			Title:    title,
			Body:     strp(alertLines(list)),
			Severity: top.Severity,
			Color:    strp(sevColor(top.Severity)),
			Lat:      &c[0],
			Lon:      &c[1],
			FenceID:  &id,
		}); err != nil {
			return made, err
		}
		made++
	}

	// New alerts covering tracked cities (at or above the chosen severity).
	if settings.CapCities {
		minRank := geo.SeverityRankString(settings.CapMinSeverity)
		var relevant []geofence.ActiveAlert
		for _, a := range alerts {
			if geo.SeverityRank(a.Severity) <= minRank {
				relevant = append(relevant, a)
			}
		}
		type loc struct {
			id       int
			name     string
			lat, lon float64
		}
		rows, err := db.Query(ctx, `SELECT id, name, latitude, longitude FROM locations`)
		if err != nil {
			return made, err
		}
		locs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (loc, error) {
			var l loc
			err := row.Scan(&l.id, &l.name, &l.lat, &l.lon)
			return l, err
		})
		if err != nil {
			return made, err
		}
		for _, l := range locs {
			var over []geofence.ActiveAlert
			for _, a := range relevant {
				if geofence.AlertCovers(a, l.lat, l.lon) {
					over = append(over, a)
				}
			}
			sort.SliceStable(over, func(i, j int) bool { return geo.SeverityRank(over[i].Severity) < geo.SeverityRank(over[j].Severity) })
			key := func(a geofence.ActiveAlert) string {
				return "city:" + jsNum(float64(l.id)) + ":alert:" + jsNum(float64(a.ID))
			}
			keys := make([]string, len(over))
			for i, a := range over {
				keys[i] = key(a)
			}
			fresh, err := store.ClaimNew(ctx, db, keys)
			if err != nil {
				return made, err
			}
			var list []geofence.ActiveAlert
			for _, a := range over {
				if fresh[key(a)] {
					list = append(list, a)
				}
			}
			if len(list) == 0 {
				continue
			}
			top := list[0]
			var title string
			if len(list) == 1 {
				sev := "Weather"
				if top.Severity != nil {
					sev = *top.Severity
				}
				title = sev + " alert for " + l.name
			} else {
				title = jsNum(float64(len(list))) + " new alerts for " + l.name
			}
			lat, lon, id := l.lat, l.lon, l.id
			if err := store.InsertNotification(ctx, db, store.NewNotification{
				Kind:       "cap-city",
				Title:      title,
				Body:       strp(alertLines(list)),
				Severity:   top.Severity,
				Color:      strp(sevColor(top.Severity)),
				Lat:        &lat,
				Lon:        &lon,
				LocationID: &id,
			}); err != nil {
				return made, err
			}
			made++
		}
	}
	return made, nil
}

// Rule is an alert_rules row (RuleRow).
type Rule struct {
	ID         int
	Scope      string // cities | zones | assets
	AssetID    *string
	FenceID    *int
	Name       string
	Metric     string
	Op         string // >= | <=
	Threshold  float64
	LocationID *int
	HoursAhead int
	Enabled    bool
}

func (r Rule) describe() string { return DescribeRule(r.Scope, r.Metric, r.Op, r.Threshold) }

func (r Rule) keyPrefix() string { return "rule:" + jsNum(float64(r.ID)) + ":" }

func loadRules(ctx context.Context, db *pgxpool.Pool) ([]Rule, error) {
	rows, err := db.Query(ctx, `SELECT id, scope, asset_id, fence_id, name, metric, op, threshold, location_id, hours_ahead, enabled
		FROM alert_rules WHERE enabled`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Rule, error) {
		var r Rule
		err := row.Scan(&r.ID, &r.Scope, &r.AssetID, &r.FenceID, &r.Name, &r.Metric, &r.Op, &r.Threshold,
			&r.LocationID, &r.HoursAhead, &r.Enabled)
		return r, err
	})
}

// checkRules: weather rules are edge-triggered per city/zone/asset: announced when the forecast first
// meets the rule, and re-armed once it no longer does (so the same spell isn't announced every 10 minutes).
func checkRules(ctx context.Context, db *pgxpool.Pool) (int, error) {
	rules, err := loadRules(ctx, db)
	if err != nil {
		return 0, err
	}
	made := 0
	for _, r := range rules {
		var n int
		switch r.Scope {
		case "zones":
			n, err = checkZoneRule(ctx, db, r)
		case "assets":
			n, err = checkAssetRule(ctx, db, r)
		default:
			n, err = checkCityRule(ctx, db, r)
		}
		made += n
		if err != nil {
			return made, err
		}
	}
	return made, nil
}

// cityPeakQuery is the WeatherPeaks query of a city rule checked at now: the forecast from the
// start of the current hour to now + hours ahead (what date_trunc('hour', now()) and
// now() + make_interval(hours => hours_ahead) gave in SQL).
func cityPeakQuery(r Rule, ids []int, now time.Time) readstore.PeakQuery {
	op := "<="
	if r.Op == ">=" {
		op = ">="
	}
	return readstore.PeakQuery{
		LocationIDs: ids,
		Metric:      r.Metric,
		Op:          op,
		Threshold:   r.Threshold,
		From:        now.Truncate(time.Hour),
		To:          now.Add(time.Duration(r.HoursAhead) * time.Hour),
	}
}

// cityRuleBody is the notification body of a city rule hit (p.First set).
func cityRuleBody(r Rule, p readstore.WeatherPeak, zoneLoc *time.Location) string {
	when := func(d time.Time) string { return WeekdayTime(d, zoneLoc) }
	if r.Metric == "thunderstorm" {
		return "Thunderstorm forecast from " + when(*p.First)
	}
	word := "lowest"
	if r.Op == ">=" {
		word = "peak"
	}
	peak := "?"
	if p.Peak != nil {
		peak = jsNum(round1(*p.Peak))
	}
	body := r.describe() + " from " + when(*p.First) + " · " + word + " " + peak
	if unit := Metrics[r.Metric].Unit; unit != "" {
		body += " " + unit
	}
	if p.PeakTime != nil {
		body += " at " + when(*p.PeakTime)
	}
	return body
}

// cityLoc is a tracked city (locations is a user table, read here; its forecast comes from the
// AlertReader).
type cityLoc struct {
	id       int
	name     string
	tz       *string
	lat, lon float64
}

func checkCityRule(ctx context.Context, db *pgxpool.Pool, r Rule) (int, error) {
	if _, ok := Metrics[r.Metric]; !ok {
		return 0, nil
	}
	rows, err := db.Query(ctx, `SELECT id, name, timezone, latitude, longitude FROM locations
		WHERE ($1::int IS NULL OR id = $1) ORDER BY id`, r.LocationID)
	if err != nil {
		return 0, err
	}
	locs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cityLoc, error) {
		var l cityLoc
		err := row.Scan(&l.id, &l.name, &l.tz, &l.lat, &l.lon)
		return l, err
	})
	if err != nil || len(locs) == 0 {
		return 0, err
	}
	ids := make([]int, len(locs))
	for i, l := range locs {
		ids[i] = l.id
	}
	peaks, err := alertsrc.For(db).WeatherPeaks(ctx, cityPeakQuery(r, ids, time.Now()))
	if err != nil {
		return 0, err
	}
	peakOf := make(map[int]readstore.WeatherPeak, len(peaks))
	for _, p := range peaks {
		peakOf[p.LocationID] = p
	}
	made := 0
	for _, l := range locs {
		p := peakOf[l.id]
		key := r.keyPrefix() + "loc:" + jsNum(float64(l.id))
		if p.First == nil {
			if err := store.Rearm(ctx, db, key); err != nil {
				return made, err
			}
			continue
		}
		claimed, err := store.ClaimOne(ctx, db, key)
		if err != nil {
			return made, err
		}
		if !claimed {
			continue
		}
		tz := "UTC"
		if l.tz != nil {
			tz = *l.tz
		}
		zoneLoc, err := loadZone(tz)
		if err != nil {
			return made, err
		}
		body := cityRuleBody(r, p, zoneLoc)
		lat, lon, id := l.lat, l.lon, l.id
		if err := store.InsertNotification(ctx, db, store.NewNotification{
			Kind:       "rule",
			Title:      r.Name + ": " + l.name,
			Body:       &body,
			Color:      strp("#8b5cf6"),
			Lat:        &lat,
			Lon:        &lon,
			LocationID: &id,
		}); err != nil {
			return made, err
		}
		made++
	}
	return made, nil
}

// assetValues is replaced in tests.
var assetValues = func(ctx context.Context, db *pgxpool.Pool, metric string, assetID *string) ([]ramus.AssetValue, error) {
	return alertsrc.For(db).AssetMetricValues(ctx, metric, assetID)
}

// checkAssetRule: a ship rule, each asset's latest value (telemetry or weather at its position)
// against the limit.
func checkAssetRule(ctx context.Context, db *pgxpool.Pool, r Rule) (int, error) {
	m, ok := ramus.AssetMetrics[r.Metric]
	if !ok {
		return 0, nil
	}
	values, err := assetValues(ctx, db, r.Metric, r.AssetID)
	if err != nil {
		return 0, err
	}
	made := 0
	for _, a := range values {
		key := r.keyPrefix() + "asset:" + a.AssetID
		hit := a.Value != nil && (r.Op == ">=" && *a.Value >= r.Threshold || r.Op != ">=" && *a.Value <= r.Threshold)
		if !hit {
			if a.Value != nil {
				if err := store.Rearm(ctx, db, key); err != nil {
					return made, err
				}
			}
			continue
		}
		claimed, err := store.ClaimOne(ctx, db, key)
		if err != nil {
			return made, err
		}
		if !claimed {
			continue
		}
		body := m.Label + " " + fmtValue(*a.Value, m.Unit) + " (limit " + opSign(r.Op) + " " + jsNum(r.Threshold) + " " + m.Unit + ")"
		if err := store.InsertNotification(ctx, db, store.NewNotification{
			Kind:  "asset-rule",
			Title: r.Name + ": " + a.Name,
			Body:  &body,
			Color: strp("#ec4899"),
			Lat:   a.Lat,
			Lon:   a.Lon,
		}); err != nil {
			return made, err
		}
		made++
	}
	return made, nil
}

// zoneRuleHit is replaced in tests.
var zoneRuleHit = zone.RuleHit

// checkZoneRule: each zone (or the one chosen) is sampled on the map grid.
func checkZoneRule(ctx context.Context, db *pgxpool.Pool, r Rule) (int, error) {
	m, ok := zone.Metrics[r.Metric]
	if !ok {
		return 0, nil
	}
	fences, err := geofence.Query(ctx, db, `WHERE ($1::int IS NULL AND listed) OR id = $1 ORDER BY id`, r.FenceID)
	if err != nil {
		return 0, err
	}
	made := 0
	for _, f := range fences {
		key := r.keyPrefix() + "fence:" + jsNum(float64(f.ID))
		hit, noData, err := zoneRuleHit(ctx, db, f.ToShape(), r.Metric, r.Op, r.Threshold, float64(r.HoursAhead))
		if err != nil {
			// Data couldn't be loaded (network, rate limit): try again next run, keep the others going.
			if ctx.Err() != nil {
				return made, ctx.Err()
			}
			log.Printf("[notify] %s / %s: %v", r.Name, f.Name, err)
			continue
		}
		if noData {
			continue // e.g. waves for a zone on land: nothing to check
		}
		if hit == nil {
			if err := store.Rearm(ctx, db, key); err != nil {
				return made, err
			}
			continue
		}
		claimed, err := store.ClaimOne(ctx, db, key)
		if err != nil {
			return made, err
		}
		if !claimed {
			continue
		}
		when := func(d time.Time) string { return WeekdayTime(d, time.UTC) + " UTC" }
		where := "(" + geo.ToFixedString(hit.PeakAt[0], 1) + ", " + geo.ToFixedString(hit.PeakAt[1], 1) + ")"
		var body string
		if r.Metric == "thunderstorm" {
			body = "Thunderstorm forecast from " + when(hit.First) + " · first near " + where
		} else {
			word := "lowest"
			if r.Op == ">=" {
				word = "peak"
			}
			body = r.describe() + " from " + when(hit.First) + " · " + word + " " + fmtValue(hit.Peak, m.Unit) +
				" at " + when(hit.PeakTime) + " " + where
		}
		color, id := f.Color, f.ID
		lat, lon := hit.PeakAt[0], hit.PeakAt[1]
		if err := store.InsertNotification(ctx, db, store.NewNotification{
			Kind:    "rule",
			Title:   r.Name + ": " + f.Name,
			Body:    &body,
			Color:   &color,
			Lat:     &lat,
			Lon:     &lon,
			FenceID: &id,
		}); err != nil {
			return made, err
		}
		made++
	}
	return made, nil
}

var checking atomic.Bool

// CheckAll runs every check once and returns how many notifications were created. A call while a
// check is running returns 0 straight away.
func CheckAll(ctx context.Context, db *pgxpool.Pool) (int, error) {
	if !checking.CompareAndSwap(false, true) {
		return 0, nil
	}
	defer checking.Store(false)
	// The fallback of the collector's webhook. On its own: voyages must not stop the other checks
	// (e.g. an older collector without the route), nor the other way round.
	voyageMade, err := CheckVoyages(ctx, db)
	if err != nil {
		log.Printf("[notify] voyages: %v", err)
	}
	settings, err := store.LoadSettings(ctx, db)
	if err != nil {
		return 0, err
	}
	capMade, err := checkCap(ctx, db, settings)
	if err != nil {
		return 0, err
	}
	ruleMade, err := checkRules(ctx, db)
	if err != nil {
		return 0, err
	}
	// Keep the history and the "announced" markers from growing forever.
	if _, err := db.Exec(ctx, `DELETE FROM notifications WHERE created_at < now() - interval '60 days'`); err != nil {
		return 0, err
	}
	if _, err := db.Exec(ctx, `DELETE FROM notify_seen WHERE seen_at < now() - interval '30 days' AND key NOT LIKE 'rule:%'`); err != nil {
		return 0, err
	}
	return voyageMade + capMade + ruleMade, nil
}

// StartScheduler runs CheckAll 45 s after start (after the first CAP ingest) and every `minutes`
// (default 10) from start, like setTimeout(run, 45 s) + setInterval(run, minutes). Stops with ctx.
func StartScheduler(ctx context.Context, db *pgxpool.Pool, minutes float64) {
	if minutes <= 0 || math.IsNaN(minutes) {
		minutes = 10
	}
	run := func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[notify] check failed: %v", r)
			}
		}()
		n, err := CheckAll(ctx, db)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("[notify] check failed: %v", err)
			}
			return
		}
		if n > 0 {
			log.Printf("[notify] %d new notification(s)", n)
		}
	}
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(45 * time.Second):
			run()
		}
	}()
	go func() {
		t := time.NewTicker(time.Duration(minutes * float64(time.Minute)))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				go run()
			}
		}
	}()
}
