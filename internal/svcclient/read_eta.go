package svcclient

// Read API client for the eta reads (readstore.EtaReader).

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"openmeteo-server/internal/readstore"
)

// EtaFix is GET /read/eta/fix: nil when the asset has no stored position.
func (c *Collector) EtaFix(ctx context.Context, assetID string, minMovingKn float64) (*readstore.EtaFix, error) {
	q := url.Values{"asset": {assetID}, "minMovingKn": {strconv.FormatFloat(minMovingKn, 'g', -1, 64)}}
	var out *readstore.EtaFix
	if err := c.c.get(ctx, c.c.short, "/read/eta/fix", q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// EtaPorts is GET /read/eta/ports.
func (c *Collector) EtaPorts(ctx context.Context, contains, prefix string) ([]readstore.EtaPort, error) {
	q := url.Values{"contains": {contains}, "prefix": {prefix}}
	var out []readstore.EtaPort
	if err := c.c.get(ctx, c.c.short, "/read/eta/ports", q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.EtaPort{}
	}
	return out, nil
}

// EtaLearned is GET /read/eta/learned (several queries and a route walk: long timeout).
func (c *Collector) EtaLearned(ctx context.Context, assetID string, toLat, toLon float64) (*readstore.EtaLearned, error) {
	q := url.Values{"asset": {assetID}, "to": {strconv.FormatFloat(toLat, 'g', -1, 64) + "," + strconv.FormatFloat(toLon, 'g', -1, 64)}}
	var out *readstore.EtaLearned
	if err := c.c.get(ctx, c.c.long, "/read/eta/learned", q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// EtaAccuracy is GET /read/eta/accuracy; a zero since is not sent (every prediction).
func (c *Collector) EtaAccuracy(ctx context.Context, route, assetID string, since time.Time) ([]readstore.EtaAccuracy, error) {
	q := url.Values{}
	if route != "" {
		q.Set("route", route)
	}
	if assetID != "" {
		q.Set("asset", assetID)
	}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339Nano))
	}
	var out []readstore.EtaAccuracy
	if err := c.c.get(ctx, c.c.short, "/read/eta/accuracy", q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.EtaAccuracy{}
	}
	return out, nil
}
