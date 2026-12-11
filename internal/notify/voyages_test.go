package notify

import (
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

func TestVoyageNotification(t *testing.T) {
	from, to := "Balikpapan", "Samarinda"
	lat, lon, dur, nm := -1.2, 116.8, 750.0, 85.24
	ts := time.Date(2026, 12, 10, 20, 5, 30, 0, time.UTC)
	for _, tc := range []struct {
		name                          string
		e                             readstore.VoyageEvent
		wantKind, wantTitle, wantBody string
	}{
		{"departed", readstore.VoyageEvent{Kind: "departed", AssetName: "KM Satu", Ts: ts, FromName: &from, Lat: &lat, Lon: &lon},
			"voyage-departed", "KM Satu departed from Balikpapan", "Departed at 2026-12-11 03:05 (UTC+7)"},
		{"departed unknown", readstore.VoyageEvent{Kind: "departed", AssetName: "KM Satu", Ts: ts},
			"voyage-departed", "KM Satu departed from an unknown place", "Departed at 2026-12-11 03:05 (UTC+7)"},
		{"arrived", readstore.VoyageEvent{Kind: "arrived", AssetName: "KM Satu", Ts: ts, FromName: &from, ToName: &to, Lat: &lat, Lon: &lon, DurationMin: &dur, DistanceNm: &nm},
			"voyage-arrived", "KM Satu arrived at Samarinda", "Arrived at 2026-12-11 03:05 (UTC+7) · from Balikpapan · 12 h 30 min · 85.2 nm"},
		{"arrived unknown", readstore.VoyageEvent{Kind: "arrived", AssetName: "KM Satu", Ts: ts, FromName: &from},
			"voyage-arrived", "KM Satu arrived at an unknown place", "Arrived at 2026-12-11 03:05 (UTC+7) · from Balikpapan"},
	} {
		n, ok := voyageNotification(tc.e, 7)
		if !ok || n.Kind != tc.wantKind || n.Title != tc.wantTitle || *n.Body != tc.wantBody || n.Lat != tc.e.Lat || n.Lon != tc.e.Lon {
			t.Errorf("%s: %v %s %q %q", tc.name, ok, n.Kind, n.Title, *n.Body)
		}
	}
	if _, ok := voyageNotification(readstore.VoyageEvent{Kind: "gap"}, 7); ok {
		t.Error("gap announced")
	}
}

func TestVoyageDuration(t *testing.T) {
	for m, want := range map[float64]string{0.4: "0 min", 59.4: "59 min", 59.6: "1 h 0 min", 750: "12 h 30 min", 1440: "1 d 0 h", 3135: "2 d 4 h"} {
		if got := voyageDuration(m); got != want {
			t.Errorf("%v: %q, want %q", m, got, want)
		}
	}
}
