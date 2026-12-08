package cap

// Generic CAP ingester (port of cap/ingest.ts): one pipeline for every feed.
//
//   feed (RSS/Atom, conditional GET) → items → embedded <alert> or linked CAP document
//   → normalise → keep-filter → store in cap_alerts → apply Update/Cancel references.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/sched"
)

const concurrency = 4

// FeedRunResult is the outcome of one feed in a run.
type FeedRunResult struct {
	FeedID    string `json:"feedId"`
	Status    string `json:"status"` // ok | not-modified | skipped | error
	Items     *int   `json:"items,omitempty"`
	NewAlerts *int   `json:"newAlerts,omitempty"`
	Fetched   *int   `json:"fetched,omitempty"`
	Error     string `json:"error,omitempty"`
}

// RunResult is the outcome of IngestAll ({ results, registerError }).
type RunResult struct {
	Results       []FeedRunResult `json:"results"`
	RegisterError *string         `json:"registerError"`
}

func readAll(res *http.Response) ([]byte, error) {
	var buf bytes.Buffer
	if res.ContentLength > 0 && res.ContentLength < 256<<20 {
		buf.Grow(int(res.ContentLength))
	}
	_, err := io.Copy(&buf, res.Body)
	return buf.Bytes(), err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// storeAlert inserts an alert (ignored if already stored) and applies its Update/Cancel references.
// It reports whether the alert was new.
func storeAlert(ctx context.Context, db *pgxpool.Pool, feedID string, a *NormalizedAlert, sourceURL, raw string) (bool, error) {
	var geometry any
	var w, s, e, n any
	if a.Geometry != nil {
		geometry = jsonString(a.Geometry)
	}
	if a.BBox != nil {
		w, s, e, n = a.BBox[0], a.BBox[1], a.BBox[2], a.BBox[3]
	}
	refs := a.References
	if refs == nil {
		refs = []Reference{}
	}
	rows, err := db.Query(ctx,
		`INSERT INTO cap_alerts (
		   feed_id, sender, identifier, sent, status, msg_type, scope, source_url, language, categories,
		   event, urgency, severity, certainty, headline, description, instruction, web, sender_name,
		   onset, effective, expires, area_desc, geometry, bbox_west, bbox_south, bbox_east, bbox_north,
		   geocodes, parameters, references_, raw_xml)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32)
		 ON CONFLICT (sender, identifier) DO NOTHING
		 RETURNING id`,
		feedID, a.Sender, a.Identifier, a.Sent, a.Status, a.MsgType, nullStr(a.Scope), nullStr(sourceURL), nullStr(a.Language), a.Categories,
		nullStr(a.Event), nullStr(a.Urgency), nullStr(a.Severity), nullStr(a.Certainty), nullStr(a.Headline), nullStr(a.Description),
		nullStr(a.Instruction), nullStr(a.Web), nullStr(a.SenderName),
		a.Onset, a.Effective, a.Expires, nullStr(a.AreaDesc), geometry, w, s, e, n,
		jsonString(a.Geocodes), jsonString(a.Parameters), jsonString(refs), nullStr(raw),
	)
	if err != nil {
		return false, err
	}
	var id int64
	found := false
	for rows.Next() {
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		found = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	// CAP Update/Cancel point at earlier messages via <references>.
	if (a.MsgType == "Update" || a.MsgType == "Cancel") && len(a.References) > 0 {
		senders := make([]string, len(a.References))
		ids := make([]string, len(a.References))
		for i, r := range a.References {
			senders[i], ids[i] = r.Sender, r.Identifier
		}
		if _, err := db.Exec(ctx,
			`UPDATE cap_alerts SET superseded_by = $1, cancelled = cancelled OR $2
			 WHERE id <> $1 AND (sender, identifier) IN (SELECT * FROM unnest($3::text[], $4::text[]))`,
			id, a.MsgType == "Cancel", senders, ids); err != nil {
			return false, err
		}
	}
	// A Cancel message itself isn't something to show on the map.
	if a.MsgType == "Cancel" {
		if _, err := db.Exec(ctx, `UPDATE cap_alerts SET cancelled = true WHERE id = $1`, id); err != nil {
			return false, err
		}
	}
	return true, nil
}

type field struct {
	col string
	val any
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func intp(n int) *int { return &n }

// IngestFeed ingests one feed. force ignores the polling interval (and conditional GET).
// Feed failures are reported in the result; err is only set when the feed state can't be written.
func IngestFeed(ctx context.Context, db *pgxpool.Pool, feed FeedConfig, force bool) (FeedRunResult, error) {
	var etag, lastModified *string
	var lastPolled *time.Time
	err := db.QueryRow(ctx,
		`INSERT INTO cap_feeds (id, name, url, country, source) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, url = EXCLUDED.url, country = EXCLUDED.country, source = EXCLUDED.source
		 RETURNING etag, last_modified, last_polled_at`,
		feed.ID, feed.Name, feed.URL, nullStr(feed.Country), feed.Source).Scan(&etag, &lastModified, &lastPolled)
	if err != nil {
		return FeedRunResult{}, err
	}
	interval := time.Duration(feed.IntervalMinutes*float64(time.Minute)) - 30*time.Second
	if !force && lastPolled != nil && time.Since(*lastPolled) < interval {
		return FeedRunResult{FeedID: feed.ID, Status: "skipped"}, nil
	}

	finish := func(fields ...field) error {
		sets := []string{"last_polled_at = now()"}
		args := []any{feed.ID}
		for i, f := range fields {
			sets = append(sets, fmt.Sprintf("%s = $%d", f.col, i+2))
			args = append(args, f.val)
		}
		_, err := db.Exec(ctx, `UPDATE cap_feeds SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...)
		return err
	}

	res, runErr := func() (FeedRunResult, error) {
		// 1. Feed index, conditional on what we saw last time.
		headers := map[string]string{}
		if !force {
			if etag != nil && *etag != "" {
				headers["If-None-Match"] = *etag
			}
			if lastModified != nil && *lastModified != "" {
				headers["If-Modified-Since"] = *lastModified
			}
		}
		status, header, body, err := httpGet(ctx, feed.URL, headers, 45*time.Second)
		if err != nil {
			return FeedRunResult{}, err
		}
		if status == http.StatusNotModified {
			if err := finish(field{"last_ok_at", time.Now()}, field{"last_error", nil}, field{"last_new_alerts", 0}); err != nil {
				return FeedRunResult{}, err
			}
			return FeedRunResult{FeedID: feed.ID, Status: "not-modified"}, nil
		}
		if status < 200 || status > 299 {
			return FeedRunResult{}, fmt.Errorf("HTTP %d", status)
		}
		doc, err := ParseXML(body)
		if err != nil {
			return FeedRunResult{}, err
		}
		body = nil // the GDACS index is large; let it go before fetching documents
		items := ParseFeed(doc)

		// 2. Recent items only.
		cutoff := time.Now().Add(-time.Duration(config.Get().CapMaxAgeHours * float64(time.Hour)))
		var recent []FeedItem
		for _, it := range items {
			if it.Published == nil || !it.Published.Before(cutoff) {
				recent = append(recent, it)
			}
		}

		newAlerts := 0
		keep := func(a *NormalizedAlert) bool { return a != nil && (feed.Keep == nil || feed.Keep(a)) }

		// 3a. Alerts embedded in the feed (GDACS).
		for _, it := range recent {
			if it.Embedded == nil {
				continue
			}
			a := NormalizeAlert(it.Embedded)
			if !keep(a) {
				continue
			}
			src := ""
			if len(it.Links) > 0 {
				src = it.Links[0]
			}
			added, err := storeAlert(ctx, db, feed.ID, a, src, "")
			if err != nil {
				return FeedRunResult{}, err
			}
			if added {
				newAlerts++
			}
		}

		// 3b. Alerts linked from the feed: download each CAP document once.
		linked := []string{}
		for _, it := range recent {
			if it.Embedded == nil && len(it.Links) > 0 {
				linked = append(linked, it.Links[0])
			}
		}
		seen := map[string]bool{}
		rows, err := db.Query(ctx, `SELECT url FROM cap_seen_urls WHERE url = ANY($1)`, linked)
		if err != nil {
			return FeedRunResult{}, err
		}
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err != nil {
				rows.Close()
				return FeedRunResult{}, err
			}
			seen[u] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return FeedRunResult{}, err
		}
		todo := []string{}
		for _, u := range linked {
			if !seen[u] && !slices.Contains(todo, u) {
				todo = append(todo, u)
			}
		}
		todo = jsSlice(todo, config.Get().CapMaxFetchesPerRun)

		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, concurrency)
		for _, u := range todo {
			wg.Add(1)
			sem <- struct{}{}
			go func(u string) {
				defer wg.Done()
				defer func() { <-sem }()
				if fetchLinked(ctx, db, feed, u, keep) {
					mu.Lock()
					newAlerts++
					mu.Unlock()
				}
			}(u)
		}
		wg.Wait()

		if err := finish(
			field{"etag", nullStr(header.Get("ETag"))},
			field{"last_modified", nullStr(header.Get("Last-Modified"))},
			field{"last_ok_at", time.Now()},
			field{"last_error", nil},
			field{"last_item_count", len(items)},
			field{"last_new_alerts", newAlerts},
		); err != nil {
			return FeedRunResult{}, err
		}
		return FeedRunResult{FeedID: feed.ID, Status: "ok", Items: intp(len(items)), NewAlerts: intp(newAlerts), Fetched: intp(len(todo))}, nil
	}()
	if runErr != nil {
		msg := runErr.Error()
		if err := finish(field{"last_error", truncateRunes(msg, 500)}); err != nil {
			return FeedRunResult{}, err
		}
		return FeedRunResult{FeedID: feed.ID, Status: "error", Error: msg}, nil
	}
	return res, nil
}

// jsSlice is list.slice(0, n).
func jsSlice(list []string, n int) []string {
	if n < 0 {
		n = max(0, len(list)+n)
	}
	if n < len(list) {
		return list[:n]
	}
	return list
}

// fetchLinked downloads one linked CAP document and stores its alert. Failures are swallowed: the URL
// isn't marked as seen, so it's retried next run.
func fetchLinked(ctx context.Context, db *pgxpool.Pool, feed FeedConfig, u string, keep func(*NormalizedAlert) bool) bool {
	status, _, body, err := httpGet(ctx, u, nil, 45*time.Second)
	if err != nil || status < 200 || status > 299 {
		return false
	}
	raw := DecodeText(body)
	doc, err := parseString(raw)
	if err != nil {
		return false
	}
	a := NormalizeAlert(FindAlert(doc))
	if _, err := db.Exec(ctx,
		`INSERT INTO cap_seen_urls (url, feed_id, ok) VALUES ($1, $2, $3) ON CONFLICT (url) DO NOTHING`,
		u, feed.ID, a != nil); err != nil {
		return false
	}
	if !keep(a) {
		return false
	}
	added, err := storeAlert(ctx, db, feed.ID, a, u, raw)
	return err == nil && added
}

// --- Runs ------------------------------------------------------------------------

var (
	runMu          sync.Mutex
	running        bool
	rerunRequested bool
	baseCtx        = context.Background()
)

func tryStart() bool {
	runMu.Lock()
	defer runMu.Unlock()
	if running {
		return false
	}
	running = true
	return true
}

// endRun clears the running flag and starts a requested rerun (see RequestIngest).
func endRun(db *pgxpool.Pool) {
	runMu.Lock()
	running = false
	rerun := rerunRequested
	rerunRequested = false
	runMu.Unlock()
	if rerun {
		RequestIngest(db)
	}
}

// RequestIngest starts an ingest in the background (e.g. after countries were added). Only feeds
// that are due run, so newly added countries are fetched and the rest are left alone. If a run is
// in progress, another one starts when it finishes.
func RequestIngest(db *pgxpool.Pool) {
	runMu.Lock()
	if running {
		rerunRequested = true
		runMu.Unlock()
		return
	}
	running = true
	ctx := baseCtx
	runMu.Unlock()

	go func() {
		res, err := ingestAllStarted(ctx, db, false)
		if err != nil {
			log.Printf("[cap] on-demand ingest failed: %v", err)
			return
		}
		added, polled := 0, 0
		for _, r := range res.Results {
			if r.NewAlerts != nil {
				added += *r.NewAlerts
			}
			if r.Status != "skipped" {
				polled++
			}
		}
		if polled > 0 {
			log.Printf("[cap] on-demand: polled %d feed(s), %d new alert(s)", polled, added)
		}
	}()
}

// IngestAll ingests every feed that's due (or all, with force). Runs are never overlapped: while
// one is in progress this returns at once with registerError saying so.
func IngestAll(ctx context.Context, db *pgxpool.Pool, force bool) (RunResult, error) {
	if !tryStart() {
		msg := "An ingest run is already in progress"
		return RunResult{Results: []FeedRunResult{}, RegisterError: &msg}, nil
	}
	return ingestAllStarted(ctx, db, force)
}

// RunNow ingests every feed now, ignoring poll intervals (POST /alerts/ingest).
func RunNow(ctx context.Context, db *pgxpool.Pool) (RunResult, error) {
	return IngestAll(ctx, db, true)
}

func ingestAllStarted(ctx context.Context, db *pgxpool.Pool, force bool) (RunResult, error) {
	defer endRun(db)
	feeds, registerError, err := AllFeeds(ctx, db)
	if err != nil {
		return RunResult{}, err
	}
	results := []FeedRunResult{}
	for _, feed := range feeds {
		r, err := IngestFeed(ctx, db, feed, force)
		if err != nil {
			return RunResult{}, err
		}
		results = append(results, r)
	}
	// Housekeeping: drop alerts long expired, and old "seen" markers.
	if _, err := db.Exec(ctx, `DELETE FROM cap_alerts WHERE COALESCE(expires, sent + interval '2 days') < now() - interval '30 days'`); err != nil {
		return RunResult{}, err
	}
	if _, err := db.Exec(ctx, `DELETE FROM cap_seen_urls WHERE fetched_at < now() - interval '30 days'`); err != nil {
		return RunResult{}, err
	}
	return RunResult{Results: results, RegisterError: registerError}, nil
}

// StartScheduler polls the feeds every CAP_INTERVAL_MINUTES (first run after 15 s); 0 disables.
func StartScheduler(ctx context.Context, db *pgxpool.Pool) {
	cfg := config.Get()
	minutes := cfg.CapIntervalMinutes
	if !(minutes > 0) {
		log.Println("CAP alert ingest disabled")
		return
	}
	runMu.Lock()
	baseCtx = ctx
	runMu.Unlock()

	log.Printf("CAP alert ingest every %v minute(s) (countries chosen in the app; default %s)", minutes, strings.Join(cfg.CapCountries, ","))
	sched.Every(ctx, "[cap] ingest", 15*time.Second, sched.Minutes(minutes), func(ctx context.Context) {
		res, err := IngestAll(ctx, db, false)
		if err != nil {
			log.Printf("[cap] ingest failed: %v", err)
			return
		}
		done, added, failed := 0, 0, 0
		for _, r := range res.Results {
			if r.Status != "skipped" {
				done++
			}
			if r.NewAlerts != nil {
				added += *r.NewAlerts
			}
			if r.Status == "error" {
				failed++
			}
		}
		if done > 0 {
			log.Printf("[cap] polled %d feed(s): %d new alert(s), %d error(s)", done, added, failed)
		}
		if res.RegisterError != nil {
			log.Printf("[cap] WMO register: %s", *res.RegisterError)
		}
	})
}
