package ramus

import (
	"context"
	"errors"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

// fakeAlerts is a readstore.AlertReader over fixed data (what the Read API would answer).
type fakeAlerts struct {
	readstore.AlertReader // WeatherPeaks / AssetMetricValues: unused here, panic
	ids                   []readstore.AssetIdentity
	fixes                 map[string][]readstore.GPSFix
	calls                 []string
	err                   error
}

func (f *fakeAlerts) AssetIdentities(context.Context) ([]readstore.AssetIdentity, error) {
	return f.ids, f.err
}

func (f *fakeAlerts) GPSFixes(_ context.Context, id string, since *time.Time) ([]readstore.GPSFix, error) {
	s := "latest"
	if since != nil {
		s = since.UTC().Format(time.RFC3339Nano)
	}
	f.calls = append(f.calls, id+"@"+s)
	if f.err != nil {
		return nil, f.err
	}
	return f.fixes[id], nil
}

func sp(s string) *string   { return &s }
func fp(v float64) *float64 { return &v }

func TestFwAssets(t *testing.T) {
	ar := &fakeAlerts{ids: []readstore.AssetIdentity{
		{AssetID: "1", Name: sp("Citra 55"), Display: sp("Citra Lima Lima")},
		{AssetID: "2", Name: nil, Display: nil},
	}}
	got, err := fwAssets(context.Background(), ar)
	if err != nil || len(got) != 2 || got[0] != (fwAsset{"1", "Citra Lima Lima"}) || got[1] != (fwAsset{"2", "2"}) {
		t.Fatalf("assets %+v %v", got, err)
	}
	if _, err := fwAssets(context.Background(), &fakeAlerts{err: errors.New("collector service: down")}); err == nil {
		t.Fatal("error swallowed")
	}
}

// Fixes keep microseconds in the database and over the Read API; the zone check truncates them to
// milliseconds itself, so both paths store the same last_time.
func TestFwFixesTruncatesToMillis(t *testing.T) {
	ar := &fakeAlerts{fixes: map[string][]readstore.GPSFix{
		"1": {{Time: time.Date(2026, 12, 10, 9, 0, 0, 123456789, time.UTC), Lat: fp(-6.5), Lon: fp(106.8), Speed: fp(10.04), Heading: nil}},
	}}
	since := time.Date(2026, 12, 10, 8, 0, 0, 5e6, time.UTC)
	got, err := fwFixes(context.Background(), ar, "1", &since)
	if err != nil || len(got) != 1 || got[0].time.Nanosecond() != 123000000 || *got[0].lat != -6.5 || got[0].heading != nil {
		t.Fatalf("fixes %+v %v", got, err)
	}
	if ar.calls[0] != "1@2026-12-10T08:00:00.005Z" {
		t.Fatalf("calls %v", ar.calls)
	}
	if got, err := fwFixes(context.Background(), ar, "none", nil); err != nil || len(got) != 0 || ar.calls[1] != "none@latest" {
		t.Fatalf("latest %v %v %v", got, err, ar.calls)
	}
}

func TestSaClientToAssetAndWhere(t *testing.T) {
	ar := &fakeAlerts{
		ids: []readstore.AssetIdentity{
			{AssetID: "7", Name: sp("Citra 55"), Display: sp("KM Citra")},
			{AssetID: "8", Name: sp("Ghost"), Display: nil},
		},
		fixes: map[string][]readstore.GPSFix{"7": {{Time: time.Now(), Lat: fp(-6.1), Lon: fp(106.9)}}},
	}
	ctx := context.Background()
	m, names, err := saClientToAsset(ctx, ar)
	if err != nil || m["citra55"] != "7" || m["kmcitra"] != "7" || m["ghost"] != "8" || len(names) != 2 {
		t.Fatalf("map %v %v", m, err)
	}

	id := "7"
	title, lat, lon, err := saWhere(ctx, ar, names, &id, "citra55")
	if err != nil || title != "KM Citra" || *lat != -6.1 || *lon != 106.9 {
		t.Fatalf("matched: %q %v %v %v", title, lat, lon, err)
	}
	// Asset without a display name or a fix: the client id, no position.
	id = "8"
	if title, lat, lon, err := saWhere(ctx, ar, names, &id, "ghost-1"); err != nil || title != "ghost-1" || lat != nil || lon != nil {
		t.Fatalf("no display: %q %v %v %v", title, lat, lon, err)
	}
	// Unmatched ship: no asset, nothing read.
	n := len(ar.calls)
	if title, lat, lon, err := saWhere(ctx, ar, names, nil, "megawati114"); err != nil || title != "megawati114" || lat != nil || lon != nil || len(ar.calls) != n {
		t.Fatalf("unmatched: %q %v %v %v", title, lat, lon, err)
	}
	// Collector down: the sync fails (and SyncShipAlerts records the error).
	ar.err = errors.New("collector service: down")
	id = "7"
	if _, _, _, err := saWhere(ctx, ar, names, &id, "citra55"); err == nil {
		t.Fatal("error swallowed")
	}
	if _, _, err := saClientToAsset(ctx, ar); err == nil {
		t.Fatal("error swallowed")
	}
}
