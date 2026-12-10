package ramus

// Alerts sent by the ships themselves (onboard monitoring, via MQTT), from SHIP_ALERTS_URL
// (port of ramus/shipAlerts.ts; the routes are in handlers/shipalerts.go).
//
//   every SHIP_ALERTS_INTERVAL_SECONDS: fetch the newest alerts and everything still firing → upsert into
//   ship_alerts → newly seen firing alerts at or above the chosen level become notifications (the bell).
//
// Ships are matched to RAMUS assets by name ("citra55" ↔ "Citra 55"); SHIP_ALERTS_CLIENT_MAP adds or overrides
// matches ("megawati114=<asset id or name>; ..."). Unmatched ships still appear under their own id.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"openmeteo-server/internal/alertsrc"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/notify/store"
	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/sched"
)

// ShipLevels are the ship alert levels, most severe first (SHIP_LEVELS).
var ShipLevels = []string{"CRITICAL", "WARNING", "INFO"}

var saLevelColor = map[string]string{"CRITICAL": "#dc2626", "WARNING": "#f59e0b", "INFO": "#3b82f6"}

// saAnnounceWithin: only alerts that started this recently are announced (so a first sync doesn't flood the bell).
const saAnnounceWithin = 6 * time.Hour

// saRemoteAlert is one alert as the sender returns it.
type saRemoteAlert struct {
	ID           float64 `json:"id"`
	AlertKey     string  `json:"alertKey"`
	ClientID     string  `json:"clientId"`
	Level        string  `json:"level"`
	Message      string  `json:"message"`
	Source       *string `json:"source"`
	Status       string  `json:"status"`
	FirstFiredAt string  `json:"firstFiredAt"`
	LastFiredAt  string  `json:"lastFiredAt"`
	ResolvedAt   *string `json:"resolvedAt"`

	history bool // loaded by the backfill: stored, never announced
}

// saNorm: s.toLowerCase().replace(/[^a-z0-9]/g, "").
func saNorm(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// saAssetName is one asset's ids and names (ramus_assets joined with ramus_assets_v).
type saAssetName = readstore.AssetIdentity

func saDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// saClientMap builds clientId (normalized) → asset_id from asset names (original RAMUS names and
// display names) plus the configured map.
func saClientMap(rows []saAssetName, extra []config.Rename) map[string]string {
	m := map[string]string{}
	for _, r := range rows {
		if r.Name != nil && *r.Name != "" {
			m[saNorm(*r.Name)] = r.AssetID
		}
		if r.Display != nil && *r.Display != "" {
			m[saNorm(*r.Display)] = r.AssetID
		}
	}
	for _, c := range extra {
		target := c.To
		id := target
		for _, r := range rows {
			if r.AssetID == target || saNorm(saDeref(r.Name)) == saNorm(target) || saNorm(saDeref(r.Display)) == saNorm(target) {
				id = r.AssetID
				break
			}
		}
		m[saNorm(c.From)] = id
	}
	return m
}

// saClientToAsset reads the asset names and builds the clientId → asset_id map; the names are
// returned too, for the notification titles.
func saClientToAsset(ctx context.Context, ar readstore.AlertReader) (map[string]string, []saAssetName, error) {
	list, err := ar.AssetIdentities(ctx)
	if err != nil {
		return nil, nil, err
	}
	return saClientMap(list, config.Get().ShipAlerts.ClientMap), list, nil
}

// saWhere is the notification title and position of a ship alert: the asset's display name
// (else the ship's client id) and its latest gps fix (nil when the ship has no asset or no fix).
func saWhere(ctx context.Context, ar readstore.AlertReader, names []saAssetName, assetID *string, clientID string) (title string, lat, lon *float64, err error) {
	title = clientID
	if assetID == nil {
		return title, nil, nil, nil
	}
	for _, n := range names {
		if n.AssetID == *assetID {
			if n.Display != nil {
				title = *n.Display
			}
			break
		}
	}
	fixes, err := ar.GPSFixes(ctx, *assetID, nil)
	if err != nil {
		return "", nil, nil, err
	}
	if len(fixes) > 0 {
		lat, lon = fixes[0].Lat, fixes[0].Lon
	}
	return title, lat, lon, nil
}

var saHTTP = &http.Client{}

type saParam struct{ k, v string }

func saFetchPage(ctx context.Context, params ...saParam) ([]saRemoteAlert, error) {
	u, err := url.Parse(config.Get().ShipAlerts.URL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("Invalid URL")
	}
	q := u.Query()
	for _, p := range params {
		q.Set(p.k, p.v)
	}
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := saHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("ship alerts HTTP %d", res.StatusCode)
	}
	var body struct {
		Data []saRemoteAlert `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, err
	}
	if body.Data == nil {
		return []saRemoteAlert{}, nil
	}
	return body.Data, nil
}

// saBackfill is SHIP_ALERTS_BACKFILL (default 3000): past alerts loaded once into an empty table,
// so the history can be browsed from the start.
var saBackfill = sync.OnceValue(func() float64 {
	v, ok := os.LookupEnv("SHIP_ALERTS_BACKFILL")
	if !ok {
		return 3000
	}
	return jsNumberFromString(v)
})

var (
	saBackfilled atomic.Bool
	saRunning    atomic.Bool
	saMu         sync.Mutex
	saLastError  *string
	saLastSync   *string
)

// ShipAlertsState returns the last sync time (toISOString) and the last error, nil when none.
func ShipAlertsState() (lastSync, lastError *string) {
	saMu.Lock()
	defer saMu.Unlock()
	return saLastSync, saLastError
}

// saRank is SHIP_LEVELS.indexOf(l.toUpperCase()).
func saRank(l string) int {
	u := strings.ToUpper(l)
	for i, x := range ShipLevels {
		if x == u {
			return i
		}
	}
	return -1
}

// saMerge is new Map([...recent, ...firing].map(a => [a.id, a])) followed by the backfilled alerts not
// in it yet (marked as history): first-seen order, last value wins.
func saMerge(recent, firing, older []saRemoteAlert) []saRemoteAlert {
	idx := map[float64]int{}
	var out []saRemoteAlert
	for _, list := range [][]saRemoteAlert{recent, firing} {
		for _, a := range list {
			if i, ok := idx[a.ID]; ok {
				out[i] = a
				continue
			}
			idx[a.ID] = len(out)
			out = append(out, a)
		}
	}
	for _, a := range older {
		if _, ok := idx[a.ID]; ok {
			continue
		}
		a.history = true
		idx[a.ID] = len(out)
		out = append(out, a)
	}
	return out
}

// saShouldAnnounce applies the notification rules to a stored alert: fresh insert, not history,
// firing, at or above the minimum level, started recently, not muted, from a selected ship.
func saShouldAnnounce(a saRemoteAlert, isNew bool, assetID *string, f store.ShipAlertFilter, now time.Time) bool {
	minRank := -1
	if f.MinLevel != "off" {
		minRank = saRank(f.MinLevel)
	}
	lvl := saRank(a.Level)
	if !isNew || a.history || a.Status != "firing" || lvl < 0 || minRank < 0 || lvl > minRank {
		return false
	}
	// Date.now() - Date.parse(firstFiredAt) > 6 h (an unparsable date is NaN: not skipped).
	if t, ok := parseDate(a.FirstFiredAt); ok && now.Sub(t) > saAnnounceWithin {
		return false
	}
	for _, k := range f.MutedKeys {
		if k == a.AlertKey {
			return false
		}
	}
	if f.Ships.Mode == "mine" && assetID == nil {
		return false
	}
	if f.Ships.Mode == "list" && !f.Ships.Includes(a.ClientID) {
		return false
	}
	return true
}

func saJSISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// SyncShipAlerts runs one sync and returns how many notifications were created.
func SyncShipAlerts(ctx context.Context, db *pgxpool.Pool, filter store.ShipAlertFilter) (int, error) {
	if config.Get().ShipAlerts.URL == "" || !saRunning.CompareAndSwap(false, true) {
		return 0, nil
	}
	defer saRunning.Store(false)
	made, err := saSync(ctx, db, filter)
	saMu.Lock()
	if err != nil {
		msg := err.Error()
		saLastError = &msg
	} else {
		saLastError = nil
		s := saJSISO(time.Now())
		saLastSync = &s
	}
	saMu.Unlock()
	return made, err
}

func saSync(ctx context.Context, db *pgxpool.Pool, filter store.ShipAlertFilter) (int, error) {
	// Newest alerts (new ones and recent resolves) + all that are still firing.
	var recent, firing []saRemoteAlert
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		recent, err = saFetchPage(gctx, saParam{"limit", "100"}, saParam{"page", "1"})
		return
	})
	g.Go(func() (err error) {
		firing, err = saFetchPage(gctx, saParam{"status", "firing"}, saParam{"limit", "200"}, saParam{"page", "1"})
		return
	})
	if err := g.Wait(); err != nil {
		return 0, err
	}
	// First run on an empty table: also load older history (these are only stored, never announced).
	var older []saRemoteAlert
	if backfill := saBackfill(); !saBackfilled.Load() && backfill > 0 {
		saBackfilled.Store(true)
		var n int
		if err := db.QueryRow(ctx, `SELECT count(*)::int AS n FROM ship_alerts`).Scan(&n); err != nil {
			return 0, err
		}
		if n < 200 {
			last := math.Ceil(backfill / 200)
			for page := 2; float64(page) <= last; page++ {
				batch, err := saFetchPage(ctx, saParam{"limit", "200"}, saParam{"page", strconv.Itoa(page)})
				if err != nil {
					return 0, err
				}
				older = append(older, batch...)
				if len(batch) < 200 {
					break
				}
			}
		}
	}
	all := saMerge(recent, firing, older)
	ar := alertsrc.For(db)
	assets, names, err := saClientToAsset(ctx, ar)
	if err != nil {
		return 0, err
	}
	made := 0
	for _, a := range all {
		var assetID *string
		if id, ok := assets[saNorm(a.ClientID)]; ok {
			assetID = &id
		}
		var inserted bool
		err := db.QueryRow(ctx,
			`INSERT INTO ship_alerts (id, alert_key, client_id, asset_id, level, message, source, status, first_fired_at, last_fired_at, resolved_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			 ON CONFLICT (id) DO UPDATE SET asset_id = EXCLUDED.asset_id, level = EXCLUDED.level, message = EXCLUDED.message,
			   status = EXCLUDED.status, last_fired_at = EXCLUDED.last_fired_at, resolved_at = EXCLUDED.resolved_at, updated_at = now()
			 RETURNING (xmax = 0) AS inserted`,
			intParam(a.ID), a.AlertKey, a.ClientID, assetID, strings.ToUpper(a.Level), a.Message, a.Source, a.Status,
			a.FirstFiredAt, a.LastFiredAt, a.ResolvedAt).Scan(&inserted)
		if err != nil {
			return made, err
		}
		if !saShouldAnnounce(a, inserted, assetID, filter, time.Now()) {
			continue
		}

		title, lat, lon, err := saWhere(ctx, ar, names, assetID, a.ClientID)
		if err != nil {
			return made, err
		}
		level := strings.ToUpper(a.Level)
		body := level + " · " + strings.ToLower(strings.ReplaceAll(a.AlertKey, "_", " ")) + " · sent by the ship"
		var color *string
		if c, ok := saLevelColor[level]; ok {
			color = &c
		}
		if err := store.InsertNotification(ctx, db, store.NewNotification{
			Kind:     "ship-alert",
			Title:    title + ": " + a.Message,
			Body:     &body,
			Severity: &level,
			Color:    color,
			Lat:      lat,
			Lon:      lon,
		}); err != nil {
			return made, err
		}
		made++
	}
	if _, err := db.Exec(ctx, `DELETE FROM ship_alerts WHERE status <> 'firing' AND COALESCE(resolved_at, last_fired_at) < now() - interval '90 days'`); err != nil {
		return made, err
	}
	return made, nil
}

// StartShipAlertScheduler syncs 10 s after start and then every SHIP_ALERTS_INTERVAL_SECONDS
// (off with an empty SHIP_ALERTS_URL or a non-positive interval). Notification filters come from
// the notification settings at each run.
func StartShipAlertScheduler(ctx context.Context, db *pgxpool.Pool) {
	cfg := config.Get().ShipAlerts
	s := cfg.IntervalSeconds
	if cfg.URL == "" || !(s > 0) {
		log.Printf("Ship alerts disabled")
		return
	}
	run := func(ctx context.Context) {
		f, err := store.ShipAlertSettings(ctx, db)
		if err == nil {
			var n int
			if n, err = SyncShipAlerts(ctx, db, f); err == nil && n > 0 {
				log.Printf("[ship-alerts] %d new alert notification(s)", n)
			}
		}
		if err != nil {
			log.Printf("[ship-alerts] sync failed: %v", err)
		}
	}
	log.Printf("Ship alerts from %s every %s s", cfg.URL, jsNumberString(s))
	sched.Every(ctx, "Ship alerts", 10*time.Second, sched.Seconds(s), run)
}
