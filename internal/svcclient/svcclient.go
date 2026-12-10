// Package svcclient is the backend's HTTP client for the internal service APIs: the collector
// (internal/collectapi) and the alert service (internal/alertapi). Calls that only start a job or
// read state use a short timeout; collect-all and the field collect are synchronous on the
// collector and get a long one.
//
// A non-2xx answer is returned as *StatusError carrying the upstream status and its
// {"error": message}, so callers can answer their own client with the same status and body.
package svcclient

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/collector"
	"openmeteo-server/internal/field"
)

const (
	// ShortTimeout bounds state reads and job triggers (sync start, request-ingest, ...).
	ShortTimeout = 30 * time.Second
	// LongTimeout bounds the synchronous jobs (collect-all, field collect, CAP ingest, ...).
	LongTimeout = 10 * time.Minute
)

// StatusError is a non-2xx answer from a service.
type StatusError struct {
	Service string // "collector" or "alerts"
	Status  int
	Message string // the upstream {"error": ...}, or a short description of the body
	Body    []byte // raw upstream body
}

func (e *StatusError) Error() string { return e.Message }

// UnavailableError is a service that could not be reached or did not answer in time.
type UnavailableError struct {
	Service string
	Msg     string // e.g. "collector service: GET /read/assets timed out after 30s"
	Err     error
}

func (e *UnavailableError) Error() string { return e.Msg }
func (e *UnavailableError) Unwrap() error { return e.Err }

// client is the shared plumbing of Collector and Alerts.
type client struct {
	service     string
	base        string
	http        *http.Client
	short, long time.Duration
	token       string // INTERNAL_TOKEN; "" sends no Authorization header
}

// SetAuth adds the internal bearer token to req (nothing when token is empty).
func SetAuth(req *http.Request, token string) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// RequireToken guards an internal API with the shared bearer token: requests without
// "Authorization: Bearer <token>" get 401 {"error"}, except GET /health (for probes). An empty
// token disables the check.
func RequireToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"missing or wrong internal token"}` + "\n"))
	})
}

func newClient(service, baseURL string, hc *http.Client) client {
	if hc == nil {
		hc = &http.Client{} // per-call timeouts come from the context
	}
	return client{service: service, base: strings.TrimRight(baseURL, "/"), http: hc, short: ShortTimeout, long: LongTimeout}
}

// do sends method path with body as JSON (nil: "{}"), bounded by timeout, and decodes a 2xx
// answer into out (nil: discard).
func (c client) do(ctx context.Context, timeout time.Duration, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if method != http.MethodGet {
		b := []byte("{}")
		if body != nil {
			var err error
			if b, err = json.Marshal(body); err != nil {
				return err
			}
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	SetAuth(req, c.token)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return c.unavailable(method, path, timeout, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("%s service: read %s: %w", c.service, path, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return statusError(c.service, res.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s service: decode %s: %w", c.service, path, err)
	}
	return nil
}

func (c client) unavailable(method, path string, timeout time.Duration, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &UnavailableError{c.service, fmt.Sprintf("%s service: %s %s timed out after %s", c.service, method, path, timeout), err}
	}
	return &UnavailableError{c.service, fmt.Sprintf("%s service: %v", c.service, err), err}
}

// get sends GET path?query, bounded by timeout, and decodes a 2xx answer into out as it streams
// in (big answers such as tracks are never held twice in memory).
func (c client) get(ctx context.Context, timeout time.Duration, path string, query url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	SetAuth(req, c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return c.unavailable(http.MethodGet, path, timeout, err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return statusError(c.service, res.StatusCode, data)
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		if ctx.Err() != nil {
			return c.unavailable(http.MethodGet, path, timeout, ctx.Err())
		}
		return fmt.Errorf("%s service: decode %s: %w", c.service, path, err)
	}
	return nil
}

func statusError(service string, status int, body []byte) *StatusError {
	var e struct {
		Error *string `json:"error"`
	}
	msg := ""
	if json.Unmarshal(body, &e) == nil && e.Error != nil {
		msg = *e.Error
	} else {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		msg = fmt.Sprintf("%s service: HTTP %d", service, status)
		if snippet != "" {
			msg += ": " + snippet
		}
	}
	return &StatusError{Service: service, Status: status, Message: msg, Body: body}
}

// ---------- collector ----------

// Collector talks to the collector service (COLLECTOR_URL).
type Collector struct{ c client }

// NewCollector returns a client for baseURL; hc may be nil.
func NewCollector(baseURL string, hc *http.Client) *Collector {
	return &Collector{c: newClient("collector", baseURL, hc)}
}

// SetTimeouts overrides the short (state, triggers) and long (synchronous jobs) timeouts.
func (c *Collector) SetTimeouts(short, long time.Duration) { c.c.short, c.c.long = short, long }

// SetToken sets the internal bearer token sent with every call (INTERNAL_TOKEN).
func (c *Collector) SetToken(token string) { c.c.token = token }

// Token is the internal bearer token (for the reverse proxy).
func (c *Collector) Token() string { return c.c.token }

// BaseURL is the collector's base URL (for the reverse proxy).
func (c *Collector) BaseURL() string { return c.c.base }

// Status is GET /status: the RAMUS ingest state and the collector's RAMUS settings. Enabled is
// nil when the collector does not report the settings.
type Status struct {
	Running         bool           `json:"running"`
	LastUsage       map[string]any `json:"lastUsage"`
	Enabled         *bool          `json:"enabled"`
	IntervalMinutes float64        `json:"intervalMinutes"`
	Resolution      string         `json:"resolution"`
	Timezone        int            `json:"timezone"`
	RetentionDays   float64        `json:"retentionDays"`
}

// Status reads the RAMUS ingest state.
func (c *Collector) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.c.do(ctx, c.c.short, http.MethodGet, "/status", nil, &s)
	return s, err
}

// CollectAll runs POST /collect-all (synchronous).
func (c *Collector) CollectAll(ctx context.Context) ([]collector.Result, error) {
	var out []collector.Result
	if err := c.c.do(ctx, c.c.long, http.MethodPost, "/collect-all", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []collector.Result{}
	}
	return out, nil
}

// CollectLocation runs POST /locations/{id}/collect and returns the stored row count.
func (c *Collector) CollectLocation(ctx context.Context, id, pastDays, forecastDays int) (int64, error) {
	var out struct {
		Rows int64 `json:"rows"`
	}
	body := map[string]int{"pastDays": pastDays, "forecastDays": forecastDays}
	err := c.c.do(ctx, c.c.long, http.MethodPost, fmt.Sprintf("/locations/%d/collect", id), body, &out)
	return out.Rows, err
}

// FieldCollect runs POST /field/collect (synchronous).
func (c *Collector) FieldCollect(ctx context.Context) (field.CollectResult, error) {
	var out field.CollectResult
	err := c.c.do(ctx, c.c.long, http.MethodPost, "/field/collect", nil, &out)
	return out, err
}

// RamusSync starts a RAMUS ingest run (POST /ramus/sync). A run already in progress is a
// *StatusError with Status 409; no RAMUS token on the collector is 400.
func (c *Collector) RamusSync(ctx context.Context) error {
	return c.c.do(ctx, c.c.short, http.MethodPost, "/ramus/sync", nil, nil)
}

// ---------- alerts ----------

// Alerts talks to the alert service (ALERTS_URL).
type Alerts struct{ c client }

// NewAlerts returns a client for baseURL; hc may be nil.
func NewAlerts(baseURL string, hc *http.Client) *Alerts {
	return &Alerts{c: newClient("alerts", baseURL, hc)}
}

// SetTimeouts overrides the short (state, triggers) and long (synchronous jobs) timeouts.
func (a *Alerts) SetTimeouts(short, long time.Duration) { a.c.short, a.c.long = short, long }

// SetToken sets the internal bearer token sent with every call (INTERNAL_TOKEN).
func (a *Alerts) SetToken(token string) { a.c.token = token }

// FencesCheck runs the asset zone check now (POST /fences/check) and returns the crossings.
func (a *Alerts) FencesCheck(ctx context.Context) (int, error) {
	var out struct {
		Crossings int `json:"crossings"`
	}
	err := a.c.do(ctx, a.c.long, http.MethodPost, "/fences/check", nil, &out)
	return out.Crossings, err
}

// CapIngest runs every CAP feed now (POST /cap/ingest, synchronous).
func (a *Alerts) CapIngest(ctx context.Context) (cap.RunResult, error) {
	var out cap.RunResult
	err := a.c.do(ctx, a.c.long, http.MethodPost, "/cap/ingest", nil, &out)
	if out.Results == nil {
		out.Results = []cap.FeedRunResult{}
	}
	return out, err
}

// CapRequestIngest asks for a background ingest of the due feeds (POST /cap/request-ingest).
func (a *Alerts) CapRequestIngest(ctx context.Context) error {
	return a.c.do(ctx, a.c.short, http.MethodPost, "/cap/request-ingest", nil, nil)
}

// CapStatus reads the monitorable countries and the register error (GET /cap/status).
func (a *Alerts) CapStatus(ctx context.Context) ([]cap.Country, *string, error) {
	var out struct {
		Countries     []cap.Country `json:"countries"`
		RegisterError *string       `json:"registerError"`
	}
	err := a.c.do(ctx, a.c.short, http.MethodGet, "/cap/status", nil, &out)
	return out.Countries, out.RegisterError, err
}

// NotificationsCheck runs the notification rules now (POST /notifications/check).
func (a *Alerts) NotificationsCheck(ctx context.Context) (int, error) {
	var out struct {
		Created int `json:"created"`
	}
	err := a.c.do(ctx, a.c.long, http.MethodPost, "/notifications/check", nil, &out)
	return out.Created, err
}

// ShipAlertsState reads the ship-alert sync state (GET /ship-alerts/state).
func (a *Alerts) ShipAlertsState(ctx context.Context) (lastSync, lastError *string, err error) {
	var out struct {
		LastSync  *string `json:"lastSync"`
		LastError *string `json:"lastError"`
	}
	err = a.c.do(ctx, a.c.short, http.MethodGet, "/ship-alerts/state", nil, &out)
	return out.LastSync, out.LastError, err
}
