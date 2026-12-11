// Package alertapi is the internal HTTP API of the alert service (MODE=alerts): CAP ingest, user
// notification checks, asset zone (fence) checks and the in-memory ship-alert / CAP state. It is
// meant for the internal network only (no auth, no CORS).
//
// Routes:
//
//	GET  /health                  {"ok": true} (DB reachable)
//	POST /events/ramus-ingested   202 {"started": bool} — zone check in the background (false: one is running)
//	POST /events/voyage           202 {"started": bool} — voyage notifications in the background (false: one is
//	                              running; it runs once more afterwards)
//	POST /fences/check            {"crossings": n} — zone check, synchronous
//	POST /cap/ingest              cap.RunNow result {"results": [...], "registerError": string|null}
//	POST /cap/request-ingest      202 {"requested": true} — cap.RequestIngest (due feeds, background)
//	POST /notifications/check     {"created": n}
//	GET  /ship-alerts/state       {"lastSync": string|null, "lastError": string|null}
//	GET  /cap/status              {"countries": [...], "registerError": string|null}
package alertapi

import (
	"context"
	"log"
	"net/http"
	"sync"
	"sync/atomic"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/ramus"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Deps are the jobs behind the routes; Default wires the real ones. Swappable for tests.
type Deps struct {
	Ping          func(ctx context.Context) error
	CheckFences   func(ctx context.Context) (int, error)
	CheckVoyages  func(ctx context.Context) (int, error)
	RequestIngest func()
	ShipAlerts    func() (lastSync, lastError *string)
	CapCountries  func(ctx context.Context) (countries []cap.Country, registerError *string)
	CapIngest     http.HandlerFunc // POST /cap/ingest
	NotifyCheck   http.HandlerFunc // POST /notifications/check
	BaseCtx       context.Context  // context for background checks (service lifetime)
}

// Default returns the real jobs for db; ctx is the service's lifetime context.
func Default(ctx context.Context, db *pgxpool.Pool) Deps {
	return Deps{
		Ping: func(ctx context.Context) error {
			_, err := db.Exec(ctx, "SELECT 1")
			return err
		},
		CheckFences:   func(ctx context.Context) (int, error) { return ramus.CheckAssetFences(ctx, db) },
		CheckVoyages:  func(ctx context.Context) (int, error) { return notify.CheckVoyages(ctx, db) },
		RequestIngest: func() { cap.RequestIngest(db) },
		ShipAlerts:    ramus.ShipAlertsState,
		CapCountries:  cap.AvailableCountries,
		CapIngest:     handlers.CapIngestHandler(db),
		NotifyCheck:   handlers.NotificationsCheckHandler(db),
		BaseCtx:       ctx,
	}
}

// New returns the alert API handler.
func New(d Deps) http.Handler {
	if d.BaseCtx == nil {
		d.BaseCtx = context.Background()
	}
	var fenceRunning atomic.Bool // one webhook-triggered check at a time
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handlers.Handle(func(w http.ResponseWriter, r *http.Request) error {
		if err := d.Ping(r.Context()); err != nil {
			return err
		}
		handlers.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return nil
	}))
	mux.HandleFunc("POST /events/ramus-ingested", func(w http.ResponseWriter, r *http.Request) {
		if !fenceRunning.CompareAndSwap(false, true) {
			handlers.WriteJSON(w, http.StatusAccepted, map[string]bool{"started": false})
			return
		}
		go func() {
			defer fenceRunning.Store(false)
			defer func() {
				if p := recover(); p != nil {
					log.Printf("[zones] asset check failed: %v", p)
				}
			}()
			n, err := d.CheckFences(d.BaseCtx)
			if err != nil {
				log.Printf("[zones] asset check failed: %v", err)
				return
			}
			if n > 0 {
				log.Printf("[zones] %d asset zone crossing(s)", n)
			}
		}()
		handlers.WriteJSON(w, http.StatusAccepted, map[string]bool{"started": true})
	})
	checkVoyages := rerunner(func() {
		n, err := d.CheckVoyages(d.BaseCtx)
		if err != nil {
			log.Printf("[voyage] notifications failed: %v", err)
			return
		}
		if n > 0 {
			log.Printf("[voyage] %d new notification(s)", n)
		}
	})
	mux.HandleFunc("POST /events/voyage", func(w http.ResponseWriter, r *http.Request) {
		handlers.WriteJSON(w, http.StatusAccepted, map[string]bool{"started": checkVoyages()})
	})
	mux.HandleFunc("POST /fences/check", handlers.Handle(func(w http.ResponseWriter, r *http.Request) error {
		n, err := d.CheckFences(context.WithoutCancel(r.Context()))
		if err != nil {
			return err
		}
		handlers.WriteJSON(w, http.StatusOK, map[string]int{"crossings": n})
		return nil
	}))
	mux.HandleFunc("POST /cap/ingest", d.CapIngest)
	mux.HandleFunc("POST /cap/request-ingest", func(w http.ResponseWriter, r *http.Request) {
		d.RequestIngest()
		handlers.WriteJSON(w, http.StatusAccepted, map[string]bool{"requested": true})
	})
	mux.HandleFunc("POST /notifications/check", d.NotifyCheck)
	mux.HandleFunc("GET /ship-alerts/state", func(w http.ResponseWriter, r *http.Request) {
		lastSync, lastError := d.ShipAlerts()
		handlers.WriteJSON(w, http.StatusOK, map[string]*string{"lastSync": lastSync, "lastError": lastError})
	})
	mux.HandleFunc("GET /cap/status", func(w http.ResponseWriter, r *http.Request) {
		countries, registerError := d.CapCountries(r.Context())
		if countries == nil {
			countries = []cap.Country{}
		}
		handlers.WriteJSON(w, http.StatusOK, map[string]any{"countries": countries, "registerError": registerError})
	})
	return mux
}

// rerunner returns a function that starts job in the background, one at a time. Called while job is
// running it returns false and job runs once more afterwards, so nothing that came in too late for
// the current run waits for the fallback poll.
func rerunner(job func()) func() (started bool) {
	var mu sync.Mutex
	var running, again bool
	safe := func() {
		defer func() {
			if p := recover(); p != nil {
				log.Printf("[alerts] background check failed: %v", p)
			}
		}()
		job()
	}
	return func() bool {
		mu.Lock()
		defer mu.Unlock()
		if running {
			again = true
			return false
		}
		running = true
		go func() {
			for {
				safe()
				mu.Lock()
				if !again {
					running = false
					mu.Unlock()
					return
				}
				again = false
				mu.Unlock()
			}
		}()
		return true
	}
}
