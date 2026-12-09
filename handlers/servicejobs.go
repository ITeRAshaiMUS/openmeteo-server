package handlers

// Jobs: every background job or in-memory job state the public routes start or show. MODE=all
// (and the collector / alert services themselves) run them in-process with LocalJobs; the backend
// (MODE=backend) uses RemoteJobs, which calls the collector and alert services over HTTP.

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync/atomic"

	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/collector"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/svcclient"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Jobs are the job / job-state calls of the public routes.
type Jobs interface {
	// CollectAll collects every location (POST /collect-all).
	CollectAll(ctx context.Context, db *pgxpool.Pool) ([]collector.Result, error)
	// CollectLocation collects one location (POST /locations/{id}/collect, POST /locations seed).
	CollectLocation(ctx context.Context, db *pgxpool.Pool, loc collector.Location, pastDays, forecastDays int) (int64, error)
	// FieldCollect collects the wind/wave/sea-level grid (POST /field/collect).
	FieldCollect(ctx context.Context, db *pgxpool.Pool) (field.CollectResult, error)
	// RamusSync starts a RAMUS ingest run; started=false means one is already running.
	// No RAMUS token is a 400 *HTTPError.
	RamusSync(ctx context.Context, db *pgxpool.Pool) (started bool, err error)
	// RamusState is the in-memory ingest state and the ingest settings shown by GET /ramus/status.
	// On error it still returns this process's settings (running=false).
	RamusState(ctx context.Context) (RamusState, error)
	// CapIngest runs every CAP feed now (POST /alerts/ingest).
	CapIngest(ctx context.Context, db *pgxpool.Pool) (cap.RunResult, error)
	// CapRequestIngest asks for a background ingest of the due feeds (after PUT /alerts/countries).
	CapRequestIngest(ctx context.Context, db *pgxpool.Pool) error
	// CapAvailableCountries lists the monitorable countries (WMO register + BMKG).
	CapAvailableCountries(ctx context.Context) (countries []cap.Country, registerError *string)
	// NotificationsCheck runs the notification rules now (POST /notifications/check).
	NotificationsCheck(ctx context.Context, db *pgxpool.Pool) (int, error)
	// FencesCheck works out which assets are inside the watched zones (PATCH /geofences/{id}).
	FencesCheck(ctx context.Context, db *pgxpool.Pool) error
	// ShipAlertsState is the ship-alert sync state shown by GET /ship-alerts.
	ShipAlertsState(ctx context.Context) (lastSync, lastError *string)
}

// RamusState is what GET /ramus/status reports about the ingest itself: the in-memory state of
// the process that runs it and that process's RAMUS settings.
type RamusState struct {
	Running         bool
	LastUsage       map[string]any // nil = never checked
	Enabled         bool           // token set and interval > 0
	IntervalMinutes float64
	Resolution      string
	Timezone        int
	RetentionDays   float64
}

// ramusSettings is RamusState without the running state, from this process's config.
func ramusSettings(cfg config.Ramus) RamusState {
	return RamusState{
		Enabled:         cfg.Token != "" && cfg.IntervalMinutes > 0,
		IntervalMinutes: cfg.IntervalMinutes,
		Resolution:      cfg.Resolution,
		Timezone:        cfg.Timezone,
		RetentionDays:   cfg.RetentionDays,
	}
}

// CollectorProxier is implemented by Jobs whose routes that fetch-and-store on read (field tiles,
// tides) are served by the collector: the public routes then hand the request to Proxy().
type CollectorProxier interface {
	CollectorProxy() http.Handler
}

type jobsHolder struct{ Jobs }

var currentJobs atomic.Pointer[jobsHolder]

// SetJobs selects the Jobs the routes use (nil: LocalJobs). Call it before serving.
func SetJobs(j Jobs) {
	if j == nil {
		j = LocalJobs{}
	}
	currentJobs.Store(&jobsHolder{j})
}

// jobs returns the Jobs in use (LocalJobs unless SetJobs chose otherwise).
func jobs() Jobs {
	if h := currentJobs.Load(); h != nil {
		return h.Jobs
	}
	return LocalJobs{}
}

// collectorProxy is the reverse proxy to the collector, or nil when the routes run locally.
func collectorProxy() http.Handler {
	if p, ok := jobs().(CollectorProxier); ok {
		return p.CollectorProxy()
	}
	return nil
}

// proxiedToCollector serves r through the collector proxy when there is one, otherwise with fn.
func proxiedToCollector(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	local := handle(fn)
	return func(w http.ResponseWriter, r *http.Request) {
		if p := collectorProxy(); p != nil {
			p.ServeHTTP(w, r)
			return
		}
		local(w, r)
	}
}

// proxiedToCollectorAt is proxiedToCollector for a route mounted under a stripped prefix: the
// proxied request goes to path on the collector (e.g. POST /history, served by HistoryRouter at "/").
func proxiedToCollectorAt(path string, fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	local := handle(fn)
	return func(w http.ResponseWriter, r *http.Request) {
		if p := collectorProxy(); p != nil {
			r2 := r.Clone(r.Context())
			r2.URL.Path, r2.URL.RawPath = path, ""
			p.ServeHTTP(w, r2)
			return
		}
		local(w, r)
	}
}

// ---------- local ----------

// LocalJobs runs every job in-process (MODE=all, the collector and alert services, tests).
type LocalJobs struct{}

func (LocalJobs) CollectAll(ctx context.Context, db *pgxpool.Pool) ([]collector.Result, error) {
	return collector.CollectAll(ctx, db)
}

func (LocalJobs) CollectLocation(ctx context.Context, db *pgxpool.Pool, loc collector.Location, pastDays, forecastDays int) (int64, error) {
	return collector.CollectLocation(ctx, db, loc, pastDays, forecastDays)
}

func (LocalJobs) FieldCollect(ctx context.Context, db *pgxpool.Pool) (field.CollectResult, error) {
	return field.CollectFields(ctx, db)
}

func (LocalJobs) RamusSync(_ context.Context, db *pgxpool.Pool) (bool, error) {
	if config.Get().Ramus.Token == "" {
		return false, badRequest("RAMUS_API_TOKEN is not set")
	}
	return ramus.StartSync(db), nil
}

func (LocalJobs) RamusState(context.Context) (RamusState, error) {
	s := ramusSettings(config.Get().Ramus)
	s.Running, s.LastUsage = ramus.Running(), ramus.LastUsage()
	return s, nil
}

func (LocalJobs) CapIngest(ctx context.Context, db *pgxpool.Pool) (cap.RunResult, error) {
	return cap.RunNow(ctx, db)
}

func (LocalJobs) CapRequestIngest(_ context.Context, db *pgxpool.Pool) error {
	cap.RequestIngest(db)
	return nil
}

func (LocalJobs) CapAvailableCountries(ctx context.Context) ([]cap.Country, *string) {
	return cap.AvailableCountries(ctx)
}

func (LocalJobs) NotificationsCheck(ctx context.Context, db *pgxpool.Pool) (int, error) {
	return notify.CheckAll(ctx, db)
}

// FencesCheck runs the geofence.CheckAssetFences hook (wired by the app; nil = nothing to do).
func (LocalJobs) FencesCheck(ctx context.Context, db *pgxpool.Pool) error {
	if check := geofence.CheckAssetFences; check != nil {
		return check(ctx, db)
	}
	return nil
}

func (LocalJobs) ShipAlertsState(context.Context) (*string, *string) {
	return ramus.ShipAlertsState()
}

// ---------- remote ----------

// RemoteJobs runs the jobs on the collector and alert services (MODE=backend). Upstream errors
// come back as *HTTPError with the upstream status and message; an unreachable service is 502.
type RemoteJobs struct {
	Collector *svcclient.Collector
	Alerts    *svcclient.Alerts
	proxy     http.Handler
}

// NewRemoteJobs returns RemoteJobs for the two services, with a reverse proxy to the collector.
func NewRemoteJobs(c *svcclient.Collector, a *svcclient.Alerts) (*RemoteJobs, error) {
	target, err := url.Parse(c.BaseURL())
	if err != nil {
		return nil, err
	}
	if target.Scheme == "" || target.Host == "" {
		return nil, errors.New("collector URL must be absolute, e.g. http://localhost:8091")
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target) // keeps the path (e.g. /field/wind/2/3/4) and the query
			pr.SetXForwarded()
			pr.Out.Header.Del("Authorization") // the user's credentials are not the collector's
			svcclient.SetAuth(pr.Out, c.Token())
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("collector proxy: %s %s: %v", r.Method, r.URL.Path, err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "collector service unavailable: " + err.Error()})
		},
	}
	return &RemoteJobs{Collector: c, Alerts: a, proxy: proxy}, nil
}

// CollectorProxy implements CollectorProxier.
func (j *RemoteJobs) CollectorProxy() http.Handler { return j.proxy }

// remoteErr turns a svcclient error into the *HTTPError the routes answer with.
func remoteErr(err error) error {
	if err == nil {
		return nil
	}
	var se *svcclient.StatusError
	if errors.As(err, &se) {
		return &HTTPError{Status: se.Status, Message: se.Message}
	}
	log.Printf("jobs: %v", err)
	return &HTTPError{Status: http.StatusBadGateway, Message: err.Error()}
}

func (j *RemoteJobs) CollectAll(ctx context.Context, _ *pgxpool.Pool) ([]collector.Result, error) {
	res, err := j.Collector.CollectAll(ctx)
	return res, remoteErr(err)
}

func (j *RemoteJobs) CollectLocation(ctx context.Context, _ *pgxpool.Pool, loc collector.Location, pastDays, forecastDays int) (int64, error) {
	n, err := j.Collector.CollectLocation(ctx, loc.ID, pastDays, forecastDays)
	return n, remoteErr(err)
}

func (j *RemoteJobs) FieldCollect(ctx context.Context, _ *pgxpool.Pool) (field.CollectResult, error) {
	res, err := j.Collector.FieldCollect(ctx)
	return res, remoteErr(err)
}

// RamusSync: 202 → started, 409 → already running; anything else (e.g. 400 no token) is an error.
func (j *RemoteJobs) RamusSync(ctx context.Context, _ *pgxpool.Pool) (bool, error) {
	err := j.Collector.RamusSync(ctx)
	var se *svcclient.StatusError
	if errors.As(err, &se) && se.Status == http.StatusConflict {
		return false, nil
	}
	return err == nil, remoteErr(err)
}

// RamusState reads the state and the settings from the collector, which runs the ingest. A
// collector that does not report settings (or is unreachable) leaves this process's settings.
func (j *RemoteJobs) RamusState(ctx context.Context) (RamusState, error) {
	out := ramusSettings(config.Get().Ramus)
	s, err := j.Collector.Status(ctx)
	if err != nil {
		return out, remoteErr(err)
	}
	out.Running, out.LastUsage = s.Running, s.LastUsage
	if s.Enabled != nil {
		out.Enabled = *s.Enabled
		out.IntervalMinutes, out.Resolution, out.Timezone, out.RetentionDays =
			s.IntervalMinutes, s.Resolution, s.Timezone, s.RetentionDays
	}
	return out, nil
}

func (j *RemoteJobs) CapIngest(ctx context.Context, _ *pgxpool.Pool) (cap.RunResult, error) {
	res, err := j.Alerts.CapIngest(ctx)
	return res, remoteErr(err)
}

func (j *RemoteJobs) CapRequestIngest(ctx context.Context, _ *pgxpool.Pool) error {
	return remoteErr(j.Alerts.CapRequestIngest(ctx))
}

// CapAvailableCountries: an unreachable alert service shows up as the register error.
func (j *RemoteJobs) CapAvailableCountries(ctx context.Context) ([]cap.Country, *string) {
	countries, registerError, err := j.Alerts.CapStatus(ctx)
	if err != nil {
		msg := err.Error()
		return []cap.Country{}, &msg
	}
	return countries, registerError
}

func (j *RemoteJobs) NotificationsCheck(ctx context.Context, _ *pgxpool.Pool) (int, error) {
	n, err := j.Alerts.NotificationsCheck(ctx)
	return n, remoteErr(err)
}

func (j *RemoteJobs) FencesCheck(ctx context.Context, _ *pgxpool.Pool) error {
	_, err := j.Alerts.FencesCheck(ctx)
	return remoteErr(err)
}

// ShipAlertsState: an unreachable alert service shows up as the last error.
func (j *RemoteJobs) ShipAlertsState(ctx context.Context) (*string, *string) {
	lastSync, lastError, err := j.Alerts.ShipAlertsState(ctx)
	if err != nil {
		msg := err.Error()
		return nil, &msg
	}
	return lastSync, lastError
}
