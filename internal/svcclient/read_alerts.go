package svcclient

// Read API client for the alert service's reads (readstore.AlertReader) and the zone rules'
// field series (POST /field/series). MODE=alerts reads collection data only through these.

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"openmeteo-server/internal/field"
	"openmeteo-server/internal/readstore"
)

// The Collector implements readstore.AlertReader through the collector's Read API.
var _ readstore.AlertReader = (*Collector)(nil)

// WeatherPeaks is GET /read/weather/peaks?location=1,2&metric=&op=&threshold=&from=&to=.
func (c *Collector) WeatherPeaks(ctx context.Context, q readstore.PeakQuery) ([]readstore.WeatherPeak, error) {
	if len(q.LocationIDs) == 0 {
		// Still validated locally, like the store does.
		if err := readstore.CheckPeakQuery(q); err != nil {
			return nil, err
		}
		return []readstore.WeatherPeak{}, nil
	}
	ids := make([]string, len(q.LocationIDs))
	for i, id := range q.LocationIDs {
		ids[i] = strconv.Itoa(id)
	}
	v := url.Values{
		"location":  {strings.Join(ids, ",")},
		"metric":    {q.Metric},
		"op":        {q.Op},
		"threshold": {strconv.FormatFloat(q.Threshold, 'g', -1, 64)},
		"from":      {q.From.UTC().Format(time.RFC3339Nano)},
		"to":        {q.To.UTC().Format(time.RFC3339Nano)},
	}
	var out []readstore.WeatherPeak
	if err := c.c.get(ctx, c.c.short, "/read/weather/peaks", v, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.WeatherPeak{}
	}
	return out, nil
}

// AssetMetricValues is GET /read/assets/values?metric=&asset=.
func (c *Collector) AssetMetricValues(ctx context.Context, metric string, assetID *string) ([]readstore.AssetValue, error) {
	v := url.Values{"metric": {metric}}
	if assetID != nil {
		v.Set("asset", *assetID)
	}
	var out []readstore.AssetValue
	if err := c.c.get(ctx, c.c.short, "/read/assets/values", v, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.AssetValue{}
	}
	return out, nil
}

// AssetIdentities is GET /read/assets/identities.
func (c *Collector) AssetIdentities(ctx context.Context) ([]readstore.AssetIdentity, error) {
	var out []readstore.AssetIdentity
	if err := c.c.get(ctx, c.c.short, "/read/assets/identities", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.AssetIdentity{}
	}
	return out, nil
}

// GPSFixes is GET /read/ramus/assets/{id}/fixes?since= (up to 20000 fixes: long timeout).
func (c *Collector) GPSFixes(ctx context.Context, assetID string, since *time.Time) ([]readstore.GPSFix, error) {
	var v url.Values
	if since != nil {
		v = url.Values{"since": {since.UTC().Format(time.RFC3339Nano)}}
	}
	var out []readstore.GPSFix
	if err := c.c.get(ctx, c.c.long, "/read/ramus/assets/"+url.PathEscape(assetID)+"/fixes", v, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.GPSFix{}
	}
	return out, nil
}

// VoyageEvents is GET /read/voyages/events?since=.
func (c *Collector) VoyageEvents(ctx context.Context, since time.Time) ([]readstore.VoyageEvent, error) {
	v := url.Values{"since": {since.UTC().Format(time.RFC3339Nano)}}
	var out []readstore.VoyageEvent
	if err := c.c.get(ctx, c.c.short, "/read/voyages/events", v, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.VoyageEvent{}
	}
	return out, nil
}

// FieldSeries runs POST /field/series: field.LoadFieldSeries in the collector (it may fetch
// missing grid points from Open-Meteo and store them, so it gets the long timeout).
func (c *Collector) FieldSeries(ctx context.Context, t field.SeriesType, points []field.Point) ([]field.PointSeries, error) {
	if points == nil {
		points = []field.Point{}
	}
	body := map[string]any{"type": t, "points": points}
	var out []field.PointSeries
	if err := c.c.do(ctx, c.c.long, http.MethodPost, "/field/series", body, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []field.PointSeries{}
	}
	return out, nil
}
