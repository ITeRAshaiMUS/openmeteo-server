package ramus

// Ship (asset) alert rules (port of ramus/assetRules.ts): limits on each asset's latest telemetry and
// the weather at its position. Checked with the other rules (internal/notify); edge-triggered per asset
// like the city/zone rules.

import "openmeteo-server/internal/readstore"

// AssetMetric is one ASSET_METRICS entry.
type AssetMetric struct {
	Label string `json:"label"`
	Unit  string `json:"unit"`
}

// AssetMetrics is ASSET_METRICS.
var AssetMetrics = map[string]AssetMetric{
	"asset_speed":   {Label: "Speed", Unit: "kn"},
	"asset_offline": {Label: "No position update for", Unit: "min"},
	"asset_rpm":     {Label: "Engine RPM", Unit: "rpm"},
	"asset_wind":    {Label: "Wind at the ship", Unit: "kn"},
	"asset_gust":    {Label: "Gusts at the ship", Unit: "kn"},
	"asset_wave":    {Label: "Waves at the ship", Unit: "m"},
}

// AssetMetricOrder is Object.keys(ASSET_METRICS).
var AssetMetricOrder = []string{"asset_speed", "asset_offline", "asset_rpm", "asset_wind", "asset_gust", "asset_wave"}

// AssetValue is the current value of a metric for one asset (nil = unknown). The values are read
// with readstore.AlertReader.AssetMetricValues (internal/alertsrc picks the database or the
// collector's Read API).
type AssetValue = readstore.AssetValue
