// Package ramus is the RAMUS vessel telemetry ingester (port of server/src/ramus/client.ts and ingest.ts).
//
// client.go is the thin client for the RAMUS Open API (https://api.ramus.asia/open-api/docs).
// Every call is authenticated with a bearer token and counts against the client's daily quota.
//
// Responses are kept as decoded JSON (map[string]any / []any / float64 ...) instead of typed
// structs, so values reach the database exactly as the TS code passed them (String(assetId), etc.).
package ramus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"openmeteo-server/internal/config"
)

// Error is RamusError: a failed RAMUS call.
type Error struct {
	Status int    // HTTP status (0 = no token / not sent)
	Code   string // body "code", else "http_<status>"
	Msg    string
	// RetryAfter is the Retry-After header in seconds (429 cooldown); 0 = not given.
	RetryAfter float64
}

func (e *Error) Error() string { return e.Msg }

// ReportLogQuery are the report-log parameters (unix seconds, endAt inclusive).
type ReportLogQuery struct {
	AssetID    string
	StartAt    float64
	EndAt      float64
	Interval   string // minute | hour | day | month
	Timezone   int
	Limit      *int
	Offset     *int
	DeviceType string
	DeviceID   string
}

// requestCount is the number of HTTP requests made since start (each one uses quota).
var requestCount atomic.Int64

// RequestCount returns the number of RAMUS requests made since start.
func RequestCount() int64 { return requestCount.Load() }

// Client talks to one RAMUS API.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// DefaultClient uses RAMUS_API_URL / RAMUS_API_TOKEN from config.
func DefaultClient() *Client {
	c := config.Get().Ramus
	return &Client{BaseURL: c.APIURL, Token: c.Token, HTTP: http.DefaultClient}
}

// newClient builds the client an ingest run uses (replaceable in tests).
var newClient = DefaultClient

// unwrap: successful responses are sometimes wrapped as {code, message, payload}; unwrap them.
func unwrap(body any) any {
	if m, ok := body.(map[string]any); ok {
		_, hasPayload := m["payload"]
		_, hasCode := m["code"]
		if hasPayload && hasCode {
			return m["payload"]
		}
	}
	return body
}

type param struct {
	key   string
	value any // string, float64, int or nil (= undefined)
}

// get performs one authenticated GET and returns the decoded (unwrapped) JSON body.
func (c *Client) get(ctx context.Context, path string, params ...param) (any, error) {
	if c.Token == "" {
		return nil, &Error{Status: 0, Code: "no_token", Msg: "RAMUS_API_TOKEN is not set"}
	}
	u, err := url.Parse(c.BaseURL + path)
	if err != nil {
		return nil, err
	}
	// URLSearchParams.set in insertion order; undefined and "" are left out.
	var qs []string
	for _, p := range params {
		var s string
		switch v := p.value.(type) {
		case nil:
			continue
		case string:
			s = v
		case float64:
			s = jsNumberString(v)
		case int:
			s = fmt.Sprint(v)
		default:
			s = fmt.Sprint(v)
		}
		if s == "" {
			continue
		}
		qs = append(qs, url.QueryEscape(p.key)+"="+url.QueryEscape(s))
	}
	u.RawQuery = strings.Join(qs, "&")

	requestCount.Add(1)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	var body any
	if json.Unmarshal(raw, &body) != nil {
		body = nil // not JSON
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		b, _ := body.(map[string]any)
		code := fmt.Sprintf("http_%d", res.StatusCode)
		if v, ok := b["code"]; ok && v != nil {
			code = jsString(v)
		}
		msg := sliceUTF16(string(raw), 200)
		if v, ok := b["message"]; ok && v != nil {
			msg = jsString(v)
		}
		e := &Error{
			Status: res.StatusCode,
			Code:   code,
			Msg:    fmt.Sprintf("RAMUS %s failed (%d): %s", path, res.StatusCode, msg),
		}
		if h := res.Header.Get("Retry-After"); h != "" {
			if retry := jsNumberFromString(h); isFinite(retry) && retry > 0 {
				e.RetryAfter = retry
			}
		}
		return nil, e
	}
	return unwrap(body), nil
}

// listAll fetches every page of a list endpoint (100 per page, at most 200 pages).
func (c *Client) listAll(ctx context.Context, path string, params ...param) ([]any, error) {
	const limit = 100
	out := []any{}
	for offset, page := 0, 0; page < 200; page, offset = page+1, offset+limit {
		p := append(append([]param{}, params...), param{"limit", limit}, param{"offset", offset})
		res, err := c.get(ctx, path, p...)
		if err != nil {
			return nil, err
		}
		m, ok := res.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("RAMUS %s: unexpected response (not an object)", path)
		}
		var items []any
		switch r := m["results"].(type) {
		case nil:
		case []any:
			items = r
		default:
			return nil, fmt.Errorf("RAMUS %s: results is not iterable", path)
		}
		out = append(out, items...)
		total, present := m["count"]
		t := jsNumber(total, present)
		if len(items) < limit || (isFinite(t) && float64(len(out)) >= t) {
			break
		}
	}
	return out, nil
}

// Auth is GET /client/auth.
func (c *Client) Auth(ctx context.Context) (any, error) { return c.get(ctx, "/client/auth") }

// Usage is GET /client/usage (dateFrom/dateTo may be "").
func (c *Client) Usage(ctx context.Context, dateFrom, dateTo string) (any, error) {
	return c.get(ctx, "/client/usage", param{"dateFrom", dateFrom}, param{"dateTo", dateTo})
}

// Assets lists every asset; filterStatus "" | "active" | "inactive".
func (c *Client) Assets(ctx context.Context, filterStatus string) ([]any, error) {
	return c.listAll(ctx, "/client/assets", param{"filterStatus", filterStatus})
}

// Devices lists every device.
func (c *Client) Devices(ctx context.Context) ([]any, error) {
	return c.listAll(ctx, "/client/devices")
}

// ReportLog is GET /client/report-log (dataSource=1): pagination fields plus one object per
// section, keyed by unix timestamp strings.
func (c *Client) ReportLog(ctx context.Context, q ReportLogQuery) (any, error) {
	var limit, offset any
	if q.Limit != nil {
		limit = *q.Limit
	}
	if q.Offset != nil {
		offset = *q.Offset
	}
	return c.get(ctx, "/client/report-log",
		param{"assetId", q.AssetID},
		param{"startAt", q.StartAt},
		param{"endAt", q.EndAt},
		param{"interval", q.Interval},
		param{"timezone", q.Timezone},
		param{"limit", limit},
		param{"offset", offset},
		param{"deviceType", q.DeviceType},
		param{"deviceId", q.DeviceID},
		param{"dataSource", 1},
	)
}
