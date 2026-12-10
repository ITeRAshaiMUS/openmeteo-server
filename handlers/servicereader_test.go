package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"openmeteo-server/internal/svcclient"
)

// assetServer is a collector answering GET /read/assets; fail makes it answer 500.
func assetServer(t *testing.T, calls *atomic.Int32, fail *atomic.Bool) *svcclient.Collector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/read/assets" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		if fail.Load() {
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"db down"}`))
			return
		}
		w.Write([]byte(`[{"asset_id":"a1","name":"KM Satu"},{"asset_id":"a3","name":null}]`))
	}))
	t.Cleanup(srv.Close)
	return svcclient.NewCollector(srv.URL, nil)
}

func TestRemoteReaderAssetCache(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	rr := NewRemoteReader(assetServer(t, &calls, &fail))
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	rr.now = func() time.Time { return now }
	ctx := context.Background()

	for range 3 {
		rows, err := rr.Assets(ctx)
		if err != nil || len(rows) != 2 {
			t.Fatalf("assets %v %v", rows, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("within TTL: %d calls", calls.Load())
	}
	now = now.Add(AssetCacheTTL)
	rr.Assets(ctx)
	if calls.Load() != 2 {
		t.Fatalf("after TTL: %d calls", calls.Load())
	}
	// Collector failing: the previous list is served.
	fail.Store(true)
	now = now.Add(AssetCacheTTL)
	rows, err := rr.Assets(ctx)
	if err != nil || len(rows) != 2 || calls.Load() != 3 {
		t.Fatalf("stale: %v %v calls %d", rows, err, calls.Load())
	}
}

func TestRemoteReaderNoCopy(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	rr := NewRemoteReader(assetServer(t, &calls, &fail))
	var se *svcclient.StatusError
	if _, err := rr.Assets(context.Background()); !errors.As(err, &se) || se.Status != 500 {
		t.Fatalf("want 500 StatusError, got %v", err)
	}
	SetReader(rr)
	t.Cleanup(func() { SetReader(nil) })
	if names := assetNames(context.Background(), nil); len(names) != 0 {
		t.Fatalf("names without a copy: %v", names)
	}
	fail.Store(false)
	rr.now = func() time.Time { return time.Now().Add(time.Hour) }
	if names := assetNames(context.Background(), nil); len(names) != 1 || names["a1"] != "KM Satu" {
		t.Fatalf("names: %v", names)
	}
}

// Read API failures reach the client as the collector's status, or 502 when it is unreachable.
func TestWriteErrorFromReadAPI(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		msg  string
	}{
		{&svcclient.StatusError{Status: 500, Message: "relation missing"}, 500, "relation missing"},
		{&svcclient.StatusError{Status: 400, Message: "at is required"}, 400, "at is required"},
		{&svcclient.UnavailableError{Service: "collector", Msg: "collector service: connection refused"}, 502, "collector service: connection refused"},
	} {
		rec := httptest.NewRecorder()
		writeError(rec, tc.err)
		var body map[string]string
		json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != tc.code || body["error"] != tc.msg {
			t.Errorf("%v: got %d %v", tc.err, rec.Code, body)
		}
	}
}

func TestReaderDefaultsToDatabase(t *testing.T) {
	if _, ok := readerFor(nil).(*RemoteReader); ok {
		t.Fatal("default reader is remote")
	}
}
