package svcclient

// Read API client for the voyage reads (readstore.VoyageReader).

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"openmeteo-server/internal/readstore"
)

// Voyages is GET /read/voyages.
func (c *Collector) Voyages(ctx context.Context, f readstore.VoyageFilter) ([]readstore.Voyage, error) {
	q := url.Values{}
	if f.AssetID != "" {
		q.Set("asset", f.AssetID)
	}
	if f.Status != "" {
		q.Set("status", f.Status)
	}
	if f.From != nil {
		q.Set("from", f.From.UTC().Format(time.RFC3339Nano))
	}
	if f.To != nil {
		q.Set("to", f.To.UTC().Format(time.RFC3339Nano))
	}
	if f.Limit != 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	var out []readstore.Voyage
	if err := c.c.get(ctx, c.c.short, "/read/voyages", q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.Voyage{}
	}
	return out, nil
}

// Voyage is GET /read/voyages/{id}: nil when there is no such voyage.
func (c *Collector) Voyage(ctx context.Context, id int64) (*readstore.Voyage, error) {
	var out *readstore.Voyage
	if err := c.c.get(ctx, c.c.short, "/read/voyages/"+strconv.FormatInt(id, 10), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// VoyagePoints is GET /read/voyages/{id}/points (a long voyage has thousands: long timeout).
func (c *Collector) VoyagePoints(ctx context.Context, id int64) ([]readstore.VoyagePoint, error) {
	var out []readstore.VoyagePoint
	if err := c.c.get(ctx, c.c.long, "/read/voyages/"+strconv.FormatInt(id, 10)+"/points", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.VoyagePoint{}
	}
	return out, nil
}

// UnknownStops is GET /read/voyages/stops.
func (c *Collector) UnknownStops(ctx context.Context) ([]readstore.UnknownStop, error) {
	var out []readstore.UnknownStop
	if err := c.c.get(ctx, c.c.short, "/read/voyages/stops", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.UnknownStop{}
	}
	return out, nil
}
