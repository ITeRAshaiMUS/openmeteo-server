package svcclient

// Read API client for the eta reads (readstore.EtaReader).

import (
	"context"
	"net/url"
	"strconv"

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
