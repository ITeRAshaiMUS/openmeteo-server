package svcclient

// Read API client for the ramus reads (readstore, GET /read/ramus/...): one method per readstore
// method, using c.c.get with c.c.short (c.c.long for readings and tracks, up to 50000 rows).

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"openmeteo-server/internal/readstore"
)

func ramusRows(out []readstore.Row) []readstore.Row {
	if out == nil {
		return []readstore.Row{}
	}
	return out
}

// RamusStatus is GET /read/ramus/status.
func (c *Collector) RamusStatus(ctx context.Context) (*readstore.RamusStatus, error) {
	var out readstore.RamusStatus
	if err := c.c.get(ctx, c.c.short, "/read/ramus/status", nil, &out); err != nil {
		return nil, err
	}
	out.Runs, out.Assets = ramusRows(out.Runs), ramusRows(out.Assets)
	return &out, nil
}

// RamusPositions is GET /read/ramus/positions?at=.
func (c *Collector) RamusPositions(ctx context.Context, at time.Time) ([]readstore.Row, error) {
	var out []readstore.Row
	q := url.Values{"at": {at.UTC().Format(time.RFC3339Nano)}}
	if err := c.c.get(ctx, c.c.short, "/read/ramus/positions", q, &out); err != nil {
		return nil, err
	}
	return ramusRows(out), nil
}

// RamusAsset is GET /read/ramus/assets/{id}; nil when the asset does not exist.
func (c *Collector) RamusAsset(ctx context.Context, id string) (*readstore.RamusAsset, error) {
	var out *readstore.RamusAsset
	if err := c.c.get(ctx, c.c.short, "/read/ramus/assets/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	if out != nil {
		if out.Asset == nil {
			out.Asset = readstore.Row{}
		}
		out.Devices, out.Latest, out.Sections = ramusRows(out.Devices), ramusRows(out.Latest), ramusRows(out.Sections)
	}
	return out, nil
}

// RamusReadings is GET /read/ramus/assets/{id}/readings?section=a,b&from=&to=&limit=.
func (c *Collector) RamusReadings(ctx context.Context, id string, sections []string, from, to time.Time, limit int) ([]readstore.Row, error) {
	var out []readstore.Row
	q := url.Values{
		"from":  {from.UTC().Format(time.RFC3339Nano)},
		"to":    {to.UTC().Format(time.RFC3339Nano)},
		"limit": {strconv.Itoa(limit)},
	}
	if len(sections) > 0 {
		q.Set("section", strings.Join(sections, ","))
	}
	if err := c.c.get(ctx, c.c.long, "/read/ramus/assets/"+url.PathEscape(id)+"/readings", q, &out); err != nil {
		return nil, err
	}
	return ramusRows(out), nil
}

// RamusTrack is GET /read/ramus/assets/{id}/track?from=&to=.
func (c *Collector) RamusTrack(ctx context.Context, id string, from, to time.Time) ([]readstore.Row, error) {
	var out []readstore.Row
	q := url.Values{"from": {from.UTC().Format(time.RFC3339Nano)}, "to": {to.UTC().Format(time.RFC3339Nano)}}
	if err := c.c.get(ctx, c.c.long, "/read/ramus/assets/"+url.PathEscape(id)+"/track", q, &out); err != nil {
		return nil, err
	}
	return ramusRows(out), nil
}
