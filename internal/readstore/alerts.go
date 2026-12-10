package readstore

import (
	"context"
	"time"
)

// AlertReader is every read of collection data the alert service makes (city and asset rules,
// asset zone crossings, ship alerts). *Store implements it on the database (MODE=all and the
// collector's Read API); *svcclient.Collector implements it over the Read API (MODE=alerts).
//
// It is kept out of Reader on purpose: the backend never needs it.
type AlertReader interface {
	// WeatherPeaks scans weather_readings of each location in q.LocationIDs over [From, To) for
	// rows meeting "metric op threshold" (thunderstorm: weather_code >= 95, threshold ignored) and
	// returns one entry per requested location, First nil when nothing met it. Metric must be a
	// weather_readings column from the notify Metrics whitelist or "thunderstorm", Op "<=" or ">=";
	// anything else is a BadParam.
	WeatherPeaks(ctx context.Context, q PeakQuery) ([]WeatherPeak, error)

	// AssetMetricValues is the current value of an asset metric (asset_speed, asset_offline,
	// asset_rpm, asset_wind, asset_gust, asset_wave) for each active asset, or only assetID when
	// given. Unknown metric = empty list. Never nil.
	AssetMetricValues(ctx context.Context, metric string, assetID *string) ([]AssetValue, error)

	// AssetIdentities lists every asset with its raw RAMUS name and its display name (after renames,
	// COALESCE(display, asset_id) is left to the caller). Never nil.
	AssetIdentities(ctx context.Context) ([]AssetIdentity, error)

	// GPSFixes returns the asset's gps fixes that have latitude and longitude: when since is nil only
	// the latest one, else every fix with time > since, ascending, at most 20000. Never nil.
	GPSFixes(ctx context.Context, assetID string, since *time.Time) ([]GPSFix, error)
}

// PeakQuery is the input of WeatherPeaks.
type PeakQuery struct {
	LocationIDs []int     `json:"locationIds"`
	Metric      string    `json:"metric"`
	Op          string    `json:"op"`
	Threshold   float64   `json:"threshold"`
	From        time.Time `json:"from"` // the caller's date_trunc('hour', now())
	To          time.Time `json:"to"`   // the caller's now() + hours ahead
}

// WeatherPeak is one location's result: when the condition is first met, and its most extreme value.
type WeatherPeak struct {
	LocationID int        `json:"locationId"`
	First      *time.Time `json:"first"`
	Peak       *float64   `json:"peak"`
	PeakTime   *time.Time `json:"peakTime"`
}

// AssetValue is the current value of a metric for one asset (nil = unknown). ramus.AssetValue is an
// alias of it.
type AssetValue struct {
	AssetID string   `json:"asset_id"`
	Name    string   `json:"name"`
	Lat     *float64 `json:"lat"`
	Lon     *float64 `json:"lon"`
	Value   *float64 `json:"value"`
}

// AssetIdentity is one row of ramus_assets joined with ramus_assets_v.
type AssetIdentity struct {
	AssetID string  `json:"asset_id"`
	Name    *string `json:"name"`    // ramus_assets.name, as RAMUS sends it
	Display *string `json:"display"` // ramus_assets_v.name, after renames
}

// GPSFix is one gps reading of an asset.
type GPSFix struct {
	Time    time.Time `json:"time"`
	Lat     *float64  `json:"lat"`
	Lon     *float64  `json:"lon"`
	Speed   *float64  `json:"speed"`
	Heading *float64  `json:"heading"`
}
