package ramus

// RAMUS telemetry ingester (port of ramus/ingest.ts).
//
//   every RAMUS_INTERVAL_MINUTES:
//     check quota (hourly) → refresh assets/devices (every 6 h) →
//     for each active asset: fetch report-log from its cursor to now, one day at a time,
//     page by page → upsert into ramus_readings → move the cursor.
//
// Paginated report-log requests skip RAMUS's per-asset cooldown, so every request is paginated.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/openmeteo"
	"openmeteo-server/internal/positions"
	"openmeteo-server/internal/sched"
)

const (
	catalogEvery = 6 * time.Hour
	usageEvery   = time.Hour
	// overlapS: re-fetch this much before the cursor so late-arriving data is picked up.
	overlapS = 15 * 60
	maxPages = 50
)

var paginationKeys = map[string]bool{"count": true, "next": true, "prev": true, "offset": true, "limit": true}

// AfterIngest is called after the assets of a run have been ingested, where ingest.ts calls
// checkAssetFences() (assets entering/leaving watched zones, using the fixes just stored).
// The fence watcher (fenceWatch.go, ported separately) sets it, e.g. in an init():
//
//	ramus.AfterIngest = func(ctx context.Context, db *pgxpool.Pool) { ... log crossings / errors ... }
//
// It must handle and log its own errors (TS: "[zones] asset check failed: ..."); a panic is
// recovered and logged. nil = no fence check.
var AfterIngest func(ctx context.Context, db *pgxpool.Pool)

// RunError is one entry of RunResult.Errors (assetId null for run-level errors).
type RunError struct {
	AssetID *string `json:"assetId"`
	Error   string  `json:"error"`
}

// RunResult is RamusRunResult.
type RunResult struct {
	Status   string     `json:"status"` // ok | partial | error | skipped
	Assets   int        `json:"assets"`
	Rows     int        `json:"rows"`
	Requests int        `json:"requests"`
	Errors   []RunError `json:"errors"`
	Message  string     `json:"message,omitempty"`
}

var (
	running atomic.Bool

	mu            sync.Mutex
	lastCatalogAt time.Time
	lastUsageAt   time.Time
	lastUsage     map[string]any // usage reply + checkedAt; nil until the first successful check
)

// Running reports whether an ingest run is in progress (ramusRunning).
func Running() bool { return running.Load() }

// LastUsage is the last quota reply plus "checkedAt" (nil = never checked). The map is a copy.
func LastUsage() map[string]any {
	mu.Lock()
	defer mu.Unlock()
	if lastUsage == nil {
		return nil
	}
	out := make(map[string]any, len(lastUsage))
	for k, v := range lastUsage {
		out[k] = v
	}
	return out
}

// --- Time windows ----------------------------------------------------------------

// DayStart is the start (unix s) of the RAMUS day containing t, for a UTC offset in hours.
func DayStart(t float64, tzHours float64) float64 {
	off := tzHours * 3600
	return math.Floor((t+off)/86400)*86400 - off
}

// DayWindows splits [from, to] into windows that never cross a day boundary (RAMUS allows minute
// buckets for same-day ranges only). At most max windows.
func DayWindows(from, to float64, tzHours float64, max float64) [][2]float64 {
	out := [][2]float64{}
	start := from
	for start <= to && float64(len(out)) < max {
		end := math.Min(DayStart(start, tzHours)+86400-1, to)
		out = append(out, [2]float64{start, end})
		start = end + 1
	}
	return out
}

// CursorStart is where a sync of one asset starts: the backfill window for a new asset, else the
// cursor stepped back 15 min for late data, but not into the previous day (an extra request).
func CursorStart(cursor *float64, now float64, tzHours float64, backfillHours float64) float64 {
	if cursor == nil {
		return now - backfillHours*3600
	}
	return math.Max(*cursor+1-overlapS, DayStart(*cursor+1, tzHours))
}

// Row is one flattened report-log value.
type Row struct {
	Section string
	Time    float64
	Data    any
}

// PayloadRows flattens a report-log payload into (section, unix time, data) rows.
// Rows are ordered by section, then time (JS keeps object order; the order is irrelevant to storage).
func PayloadRows(payload any) ([]Row, error) {
	var entries map[string]any
	switch p := payload.(type) {
	case nil:
		return nil, errors.New("Cannot convert undefined or null to object")
	case map[string]any:
		entries = p
	case []any:
		entries = make(map[string]any, len(p))
		for i, v := range p {
			entries[fmt.Sprint(i)] = v
		}
	default:
		return []Row{}, nil
	}
	sections := make([]string, 0, len(entries))
	for k := range entries {
		sections = append(sections, k)
	}
	sort.Strings(sections)
	rows := []Row{}
	for _, section := range sections {
		if paginationKeys[section] {
			continue
		}
		var values map[string]any
		switch v := entries[section].(type) {
		case map[string]any:
			values = v
		default:
			continue // null, scalar or array
		}
		start := len(rows)
		for ts, data := range values {
			t := jsNumberFromString(ts)
			if !isFinite(t) || data == nil {
				continue
			}
			rows = append(rows, Row{Section: section, Time: t, Data: data})
		}
		part := rows[start:]
		sort.SliceStable(part, func(i, j int) bool { return part[i].Time < part[j].Time })
	}
	return rows, nil
}

// --- Storage ---------------------------------------------------------------------

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func storeAssets(ctx context.Context, db *pgxpool.Pool, all []any, activeIDs map[string]bool) error {
	ids := make([]string, 0, len(all))
	for _, item := range all {
		a := asMap(item)
		id := jsStringOf(a, "assetId")
		ids = append(ids, id)
		createdAt, err := timeParam(a["createdAt"])
		if err != nil {
			return err
		}
		updatedAt, err := timeParam(a["updatedAt"])
		if err != nil {
			return err
		}
		if _, err := db.Exec(ctx,
			`INSERT INTO ramus_assets (asset_id, name, status, active, asset_type, asset_category, company_id, company_name,
			                           metadata, device_count, created_at, updated_at, synced_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12, now())
			 ON CONFLICT (asset_id) DO UPDATE SET
			   name = EXCLUDED.name, status = EXCLUDED.status, active = EXCLUDED.active, asset_type = EXCLUDED.asset_type,
			   asset_category = EXCLUDED.asset_category, company_id = EXCLUDED.company_id, company_name = EXCLUDED.company_name,
			   metadata = EXCLUDED.metadata, device_count = EXCLUDED.device_count, created_at = EXCLUDED.created_at,
			   updated_at = EXCLUDED.updated_at, synced_at = now()`,
			id, textParam(a["name"]), textParam(a["status"]), activeIDs[id], textParam(a["assetType"]),
			textParam(a["assetCategory"]), textParam(a["companyId"]), textParam(a["companyName"]),
			jsonParam(a["metadata"]), intParam(a["deviceCount"]), createdAt, updatedAt,
		); err != nil {
			return err
		}
	}
	// Assets no longer returned (access removed) stop being ingested but keep their history.
	_, err := db.Exec(ctx, `UPDATE ramus_assets SET active = false WHERE NOT (asset_id = ANY($1::text[]))`, ids)
	return err
}

func storeDevices(ctx context.Context, db *pgxpool.Pool, all []any) error {
	for _, item := range all {
		d := asMap(item)
		var assetID any
		if v := d["assetId"]; v != nil {
			assetID = jsString(v)
		}
		createdAt, err := timeParam(d["createdAt"])
		if err != nil {
			return err
		}
		updatedAt, err := timeParam(d["updatedAt"])
		if err != nil {
			return err
		}
		if _, err := db.Exec(ctx,
			`INSERT INTO ramus_devices (device_id, unique_id, name, status, asset_id, asset_name, device_type_id,
			                            device_type_name, description, metadata, created_at, updated_at, synced_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12, now())
			 ON CONFLICT (device_id) DO UPDATE SET
			   unique_id = EXCLUDED.unique_id, name = EXCLUDED.name, status = EXCLUDED.status, asset_id = EXCLUDED.asset_id,
			   asset_name = EXCLUDED.asset_name, device_type_id = EXCLUDED.device_type_id,
			   device_type_name = EXCLUDED.device_type_name, description = EXCLUDED.description,
			   metadata = EXCLUDED.metadata, created_at = EXCLUDED.created_at, updated_at = EXCLUDED.updated_at, synced_at = now()`,
			jsStringOf(d, "deviceId"), textParam(d["uniqueId"]), textParam(d["name"]), textParam(d["status"]), assetID,
			textParam(d["assetName"]), textParam(d["deviceTypeId"]), textParam(d["deviceTypeName"]),
			textParam(d["description"]), jsonParam(d["metadata"]), createdAt, updatedAt,
		); err != nil {
			return err
		}
	}
	return nil
}

// readingChunks splits rows into the column arrays of the bulk upsert, 1000 rows per chunk.
func readingChunks(rows []Row) (sections [][]string, times [][]float64, data [][]string) {
	for i := 0; i < len(rows); i += 1000 {
		chunk := rows[i:min(i+1000, len(rows))]
		s := make([]string, len(chunk))
		t := make([]float64, len(chunk))
		d := make([]string, len(chunk))
		for j, r := range chunk {
			s[j], t[j] = r.Section, r.Time
			d[j], _ = jsonParam(r.Data).(string)
		}
		sections, times, data = append(sections, s), append(times, t), append(data, d)
	}
	return
}

func storeReadings(ctx context.Context, db *pgxpool.Pool, assetID string, rows []Row) (int, error) {
	sections, times, data := readingChunks(rows)
	for i := range sections {
		if _, err := db.Exec(ctx,
			`INSERT INTO ramus_readings (asset_id, section, time, data)
			 SELECT $1, s, to_timestamp(t), d::jsonb FROM unnest($2::text[], $3::float8[], $4::text[]) AS x(s, t, d)
			 ON CONFLICT (asset_id, section, time) DO UPDATE SET data = EXCLUDED.data, fetched_at = now()`,
			assetID, sections[i], times[i], data[i],
		); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

type syncState struct {
	lastTime      *float64
	status        string
	err           *string
	cooldownUntil *time.Time
}

func setState(ctx context.Context, db *pgxpool.Pool, assetID string, f syncState) error {
	_, err := db.Exec(ctx,
		`INSERT INTO ramus_sync_state (asset_id, last_time, last_run_at, last_status, last_error, cooldown_until)
		 VALUES ($1, to_timestamp($2), now(), $3, $4, $5)
		 ON CONFLICT (asset_id) DO UPDATE SET
		   last_time = COALESCE(EXCLUDED.last_time, ramus_sync_state.last_time),
		   last_run_at = now(), last_status = EXCLUDED.last_status, last_error = EXCLUDED.last_error,
		   cooldown_until = EXCLUDED.cooldown_until`,
		assetID, f.lastTime, f.status, f.err, f.cooldownUntil)
	return err
}

// --- Sync ------------------------------------------------------------------------

// SyncCatalog refreshes ramus_assets and ramus_devices from RAMUS.
func SyncCatalog(ctx context.Context, db *pgxpool.Pool) (assets, devices int, err error) {
	return syncCatalog(ctx, db, newClient())
}

func syncCatalog(ctx context.Context, db *pgxpool.Pool, c *Client) (int, int, error) {
	all, err := c.Assets(ctx, "")
	if err != nil {
		return 0, 0, err
	}
	active, err := c.Assets(ctx, "active")
	if err != nil {
		return 0, 0, err
	}
	devs, err := c.Devices(ctx)
	if err != nil {
		return 0, 0, err
	}
	activeIDs := map[string]bool{}
	for _, a := range active {
		activeIDs[jsStringOf(asMap(a), "assetId")] = true
	}
	if err := storeAssets(ctx, db, all, activeIDs); err != nil {
		return 0, 0, err
	}
	if err := storeDevices(ctx, db, devs); err != nil {
		return 0, 0, err
	}
	mu.Lock()
	lastCatalogAt = time.Now()
	mu.Unlock()
	return len(all), len(devs), nil
}

// fetchWindow fetches one window page by page, handing each payload to store. Returns rows stored.
func fetchWindow(ctx context.Context, c *Client, assetID string, from, to float64,
	store func(rows []Row) (int, error)) (int, error) {
	cfg := config.Get().Ramus
	rows := 0
	offset := 0
	for page := 0; page < maxPages; page++ {
		limit, off := cfg.PageSize, offset
		payload, err := c.ReportLog(ctx, ReportLogQuery{
			AssetID:  assetID,
			StartAt:  from,
			EndAt:    to,
			Interval: cfg.Resolution,
			Timezone: cfg.Timezone,
			Limit:    &limit,
			Offset:   &off,
		})
		if err != nil {
			return rows, err
		}
		pr, err := PayloadRows(payload)
		if err != nil {
			return rows, err
		}
		n, err := store(pr)
		if err != nil {
			return rows, err
		}
		rows += n
		// RAMUS may return fewer buckets than asked for (it caps pages at 100): advance by what it actually
		// used (its "limit" in the reply), else by the buckets received, and keep going until "count" is reached.
		next, ok := nextOffset(payload, pr, offset)
		if !ok {
			break
		}
		offset = next
	}
	return rows, nil
}

// nextOffset is the paging step of fetchWindow: the next offset, or false when the window is done.
func nextOffset(payload any, rows []Row, offset int) (int, bool) {
	p := asMap(payload)
	cv, cok := p["count"]
	lv, lok := p["limit"]
	total := jsNumber(cv, cok)
	used := jsNumber(lv, lok)
	times := map[float64]bool{}
	for _, r := range rows {
		times[r.Time] = true
	}
	step := float64(len(times))
	if isFinite(used) && used > 0 {
		step = used
	}
	if step <= 0 {
		return offset, false
	}
	next := float64(offset) + step
	if !isFinite(total) || next >= total {
		return int(next), false
	}
	return int(next), true
}

type assetResult struct {
	rows int
	err  string
}

// syncAsset brings one asset up to date (within maxDaysPerRun). Returns an error only for 401
// (and database failures while recording an error).
func syncAsset(ctx context.Context, db *pgxpool.Pool, c *Client, assetID string, quotaLeft func() bool) (assetResult, error) {
	var last *float64
	var cooldown *time.Time
	r, err := db.Query(ctx,
		`SELECT extract(epoch FROM last_time)::float8 AS last, cooldown_until AS cooldown FROM ramus_sync_state WHERE asset_id = $1`,
		assetID)
	if err != nil {
		return assetResult{}, err
	}
	if r.Next() {
		if err := r.Scan(&last, &cooldown); err != nil {
			r.Close()
			return assetResult{}, err
		}
	}
	r.Close()
	if err := r.Err(); err != nil {
		return assetResult{}, err
	}
	if cooldown != nil && cooldown.After(time.Now()) {
		return assetResult{}, nil
	}

	cfg := config.Get().Ramus
	now := math.Floor(float64(time.Now().UnixMilli()) / 1000)
	tz := float64(cfg.Timezone)
	from := CursorStart(last, now, tz, cfg.BackfillHours)
	rows := 0
	fail := func(err error) (assetResult, error) {
		var re *Error
		if errors.As(err, &re) && re.Status == 401 {
			return assetResult{rows: rows}, err
		}
		var until *time.Time
		if errors.As(err, &re) && re.Status == 429 {
			retry := re.RetryAfter
			if retry == 0 {
				retry = 60
			}
			t := time.Now().Add(time.Duration(retry * float64(time.Second)))
			until = &t
		}
		msg := err.Error()
		if serr := setState(ctx, db, assetID, syncState{status: "error", err: &msg, cooldownUntil: until}); serr != nil {
			return assetResult{rows: rows}, serr
		}
		return assetResult{rows: rows, err: msg}, nil
	}
	for _, w := range DayWindows(from, now, tz, cfg.MaxDaysPerRun) {
		if !quotaLeft() {
			break
		}
		n, err := fetchWindow(ctx, c, assetID, w[0], w[1], func(pr []Row) (int, error) {
			return storeReadings(ctx, db, assetID, pr)
		})
		if err != nil {
			return fail(err) // rows of a failed window are not counted (TS: the await throws)
		}
		rows += n
		buildPositions(ctx, db, assetID, w[0], w[1])
		end := w[1]
		if err := setState(ctx, db, assetID, syncState{lastTime: &end, status: "ok"}); err != nil {
			return fail(err)
		}
	}
	return assetResult{rows: rows}, nil
}

func refreshUsage(ctx context.Context, c *Client, force bool) error {
	mu.Lock()
	if !force && time.Since(lastUsageAt) < usageEvery {
		mu.Unlock()
		return nil
	}
	lastUsageAt = time.Now()
	mu.Unlock()
	u, err := c.Usage(ctx, "", "")
	if err != nil {
		var re *Error
		if errors.As(err, &re) && re.Status == 401 {
			return err
		}
		log.Printf("[ramus] usage check failed: %v", err)
		return nil
	}
	m := map[string]any{}
	if um, ok := u.(map[string]any); ok {
		for k, v := range um {
			m[k] = v
		}
	}
	m["checkedAt"] = openmeteo.ISOString(time.Now())
	mu.Lock()
	lastUsage = m
	mu.Unlock()
	return nil
}

// ingestAssetIDs lists the assets to ingest: wanted (RAMUS_ASSET_IDS) when given, else every active one.
func ingestAssetIDs(ctx context.Context, db *pgxpool.Pool, wanted []string) ([]string, error) {
	sql, args := `SELECT asset_id FROM ramus_assets WHERE active ORDER BY asset_id`, []any(nil)
	if len(wanted) > 0 {
		sql, args = `SELECT asset_id FROM ramus_assets WHERE asset_id = ANY($1::text[]) ORDER BY asset_id`, []any{wanted}
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// buildPositions refreshes collection.positions for telemetry just stored in [from, to] (unix s).
// Best effort: the readings are safe, and the nightly rebuild retries.
func buildPositions(ctx context.Context, db *pgxpool.Pool, assetID string, from, to float64) {
	if _, err := positions.Rebuild(ctx, db, assetID, time.Unix(int64(from), 0), time.Unix(int64(to), 0)); err != nil {
		log.Printf("[positions] %s: %v", assetID, err)
	}
}

// Ingest is one ingest run (ingestRamus). Never overlaps itself: while a run is in progress it
// returns status "skipped". force refreshes the asset/device list and quota now.
func Ingest(ctx context.Context, db *pgxpool.Pool, force bool) RunResult {
	if config.Get().Ramus.Token == "" {
		return RunResult{Status: "skipped", Errors: []RunError{}, Message: "RAMUS_API_TOKEN is not set"}
	}
	if !running.CompareAndSwap(false, true) {
		return RunResult{Status: "skipped", Errors: []RunError{}, Message: "A RAMUS ingest run is already in progress"}
	}
	return ingestStarted(ctx, db, force)
}

// StartSync starts a forced run in the background (POST /ramus/sync). It returns false, without
// starting anything, when a run is already in progress.
func StartSync(db *pgxpool.Pool) bool {
	if !running.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ramus] manual run failed: %v", r)
			}
		}()
		ingestStarted(context.Background(), db, true)
	}()
	return true
}

// ingestStarted runs once the running flag is held; it clears the flag when done.
func ingestStarted(ctx context.Context, db *pgxpool.Pool, force bool) (result RunResult) {
	cfg := config.Get().Ramus
	c := newClient()
	startRequests := RequestCount()
	var runID *int64
	result = RunResult{Status: "ok", Errors: []RunError{}}
	defer func() {
		if r := recover(); r != nil {
			result.Status = "error"
			result.Message = fmt.Sprint(r)
		}
		result.Requests = int(RequestCount() - startRequests)
		if runID != nil {
			var errText *string
			if result.Message != "" {
				errText = &result.Message
			} else if len(result.Errors) > 0 {
				lines := make([]string, len(result.Errors))
				for i, e := range result.Errors {
					id := "-"
					if e.AssetID != nil {
						id = *e.AssetID
					}
					lines[i] = id + ": " + e.Error
				}
				s := sliceUTF16(strings.Join(lines, "\n"), 4000)
				errText = &s
			}
			if _, err := db.Exec(context.WithoutCancel(ctx),
				`UPDATE ramus_runs SET finished_at = now(), status = $2, assets = $3, rows_upserted = $4, requests = $5, error = $6 WHERE id = $1`,
				*runID, result.Status, result.Assets, result.Rows, result.Requests, errText); err != nil {
				log.Printf("[ramus] run log failed: %v", err)
			}
		}
		running.Store(false)
	}()

	fail := func(err error) RunResult {
		result.Status = "error"
		result.Message = err.Error()
		return result
	}

	var id int64
	if err := db.QueryRow(ctx, `INSERT INTO ramus_runs (status) VALUES ('running') RETURNING id`).Scan(&id); err != nil {
		return fail(err)
	}
	runID = &id
	if err := refreshUsage(ctx, c, force); err != nil {
		return fail(err)
	}
	// Calls made since the last usage check aren't in lastUsage yet, so subtract them.
	usage := LastUsage()
	usageBase := RequestCount()
	quotaLeft := func() bool {
		if usage == nil {
			return true
		}
		v, ok := usage["remaining_quota"]
		return jsNumber(v, ok)-float64(RequestCount()-usageBase) > cfg.QuotaReserve
	}

	if !quotaLeft() {
		result.Status = "skipped"
		result.Message = fmt.Sprintf("Daily RAMUS quota nearly used (%s left)", jsStringOf(usage, "remaining_quota"))
		return result
	}

	var known int
	if err := db.QueryRow(ctx, `SELECT count(*)::int FROM (SELECT 1 FROM ramus_assets LIMIT 1) x`).Scan(&known); err != nil {
		return fail(err)
	}
	mu.Lock()
	catalogDue := time.Since(lastCatalogAt) > catalogEvery
	mu.Unlock()
	if force || known == 0 || catalogDue {
		nAssets, nDevices, err := syncCatalog(ctx, db, c)
		if err != nil {
			var re *Error
			if errors.As(err, &re) && re.Status == 401 {
				return fail(err)
			}
			result.Errors = append(result.Errors, RunError{Error: "catalog: " + err.Error()})
		} else {
			log.Printf("[ramus] catalog: %d asset(s), %d device(s)", nAssets, nDevices)
		}
	}

	ids, err := ingestAssetIDs(ctx, db, cfg.AssetIDs)
	if err != nil {
		return fail(err)
	}
	for _, assetID := range ids {
		if !quotaLeft() {
			result.Errors = append(result.Errors, RunError{Error: "Stopped early: daily quota reserve reached"})
			break
		}
		r, err := syncAsset(ctx, db, c, assetID, quotaLeft)
		if err != nil {
			return fail(err)
		}
		result.Assets++
		result.Rows += r.rows
		if r.err != "" {
			id := assetID
			result.Errors = append(result.Errors, RunError{AssetID: &id, Error: r.err})
		}
	}

	// Assets entering/leaving watched zones (uses the fixes just stored): checkAssetFences().
	if hook := AfterIngest; hook != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[zones] asset check failed: %v", r)
				}
			}()
			hook(ctx, db)
		}()
	}

	if cfg.RetentionDays > 0 {
		if _, err := db.Exec(ctx, `DELETE FROM ramus_readings WHERE time < now() - $1::int * interval '1 day'`, cfg.RetentionDays); err != nil {
			return fail(err)
		}
		if _, err := db.Exec(ctx, `DELETE FROM asset_weather WHERE time < now() - $1::int * interval '1 day'`, cfg.RetentionDays); err != nil {
			return fail(err)
		}
	}
	if len(result.Errors) > 0 {
		if result.Assets > len(result.Errors) {
			result.Status = "partial"
		} else {
			result.Status = "error"
		}
	}
	return result
}

// ApplyRenames stores the display-name overrides from RAMUS_RENAME_ASSETS / RAMUS_RENAME_COMPANIES
// (replacing earlier ones). Call once at startup, after Migrate.
func ApplyRenames(ctx context.Context, db *pgxpool.Pool) error {
	cfg := config.Get().Ramus
	type rename struct{ kind, key, display string }
	var rows []rename
	for _, r := range cfg.RenameAssets {
		rows = append(rows, rename{"asset", r.From, r.To})
	}
	for _, r := range cfg.RenameCompanies {
		rows = append(rows, rename{"company", r.From, r.To})
	}
	if _, err := db.Exec(ctx, `DELETE FROM ramus_renames`); err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := db.Exec(ctx,
			`INSERT INTO ramus_renames (kind, key, display) VALUES ($1, $2, $3) ON CONFLICT (kind, key) DO UPDATE SET display = EXCLUDED.display`,
			r.kind, r.key, r.display); err != nil {
			return err
		}
	}
	if len(rows) > 0 {
		parts := make([]string, len(rows))
		for i, r := range rows {
			parts[i] = r.key + " → " + r.display
		}
		log.Printf("RAMUS display names: %s", strings.Join(parts, ", "))
	}
	return nil
}

// StartScheduler runs Ingest 20 s after start and then every RAMUS_INTERVAL_MINUTES
// (off without RAMUS_API_TOKEN or with RAMUS_INTERVAL_MINUTES <= 0).
func StartScheduler(ctx context.Context, db *pgxpool.Pool) {
	cfg := config.Get().Ramus
	minutes := cfg.IntervalMinutes
	if cfg.Token == "" {
		log.Printf("RAMUS ingest disabled (set RAMUS_API_TOKEN to enable)")
		return
	}
	if !(minutes > 0) {
		log.Printf("RAMUS ingest disabled (RAMUS_INTERVAL_MINUTES=0)")
		return
	}
	run := func(ctx context.Context) {
		r := Ingest(ctx, db, false)
		if r.Status == "skipped" {
			if r.Message != "" && !strings.Contains(r.Message, "in progress") {
				log.Printf("[ramus] skipped: %s", r.Message)
			}
			return
		}
		log.Printf("[ramus] %s: %d asset(s), %d row(s), %d request(s)", r.Status, r.Assets, r.Rows, r.Requests)
		if r.Message != "" {
			log.Printf("[ramus] %s", r.Message)
		}
		for _, e := range r.Errors {
			id := "-"
			if e.AssetID != nil {
				id = *e.AssetID
			}
			log.Printf("[ramus] %s: %s", id, e.Error)
		}
	}
	log.Printf("RAMUS ingest every %s minute(s), %s resolution", jsNumberString(minutes), cfg.Resolution)
	sched.Every(ctx, "RAMUS ingest", 20*time.Second, sched.Minutes(minutes), run)
}
