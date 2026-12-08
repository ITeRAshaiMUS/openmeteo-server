package tiles

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type upstream struct {
	hits, active, peak atomic.Int32
	delay              time.Duration
	ua                 atomic.Value
}

func (u *upstream) server(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.hits.Add(1)
		n := u.active.Add(1)
		defer u.active.Add(-1)
		for {
			p := u.peak.Load()
			if n <= p || u.peak.CompareAndSwap(p, n) {
				break
			}
		}
		u.ua.Store(r.UserAgent())
		time.Sleep(u.delay)
		switch {
		case strings.HasPrefix(r.URL.Path, "/3/"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasPrefix(r.URL.Path, "/4/"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.Write([]byte("tile " + r.URL.Path))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func testLayer(url string, conc int) *Layer {
	return &Layer{ID: "test", URL: url + "/{z}/{x}/{y}.png", Ext: "png", ContentType: "image/png", MaxZoom: 10, MaxAgeDays: 1, Concurrency: conc}
}

func TestCollectAndRead(t *testing.T) {
	u := &upstream{}
	s := u.server(t)
	c := New(t.TempDir(), "test-agent/1")
	l := testLayer(s.URL, 2)
	ctx := context.Background()

	body, err := c.CollectTile(ctx, l, 2, 1, 3)
	if err != nil || string(body) != "tile /2/1/3.png" {
		t.Fatalf("body %q err %v", body, err)
	}
	if u.ua.Load() != "test-agent/1" {
		t.Errorf("user agent %v", u.ua.Load())
	}
	file := filepath.Join(c.Dir, "test", "2", "1", "3.png")
	if b, _ := os.ReadFile(file); !bytes.Equal(b, body) {
		t.Fatal("not stored")
	}
	cached, ok := c.ReadCached(l, 2, 1, 3)
	if !ok || !bytes.Equal(cached.Body, body) || cached.Age > time.Minute {
		t.Fatal("ReadCached")
	}
	if !c.Fresh(l, 2, 1, 3) || c.Fresh(l, 2, 1, 2) {
		t.Fatal("Fresh")
	}
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(file, old, old)
	if c.Fresh(l, 2, 1, 3) {
		t.Fatal("stale tile counted fresh")
	}

	// 404 → empty marker, nil body; a later success removes the marker.
	body, err = c.CollectTile(ctx, l, 3, 0, 0)
	if err != nil || body != nil {
		t.Fatalf("empty: %v %v", body, err)
	}
	marker := filepath.Join(c.Dir, "test", "3", "0", "0.png.empty")
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("no marker")
	}
	if cached, ok := c.ReadCached(l, 3, 0, 0); !ok || cached.Body != nil {
		t.Fatal("marker not read as empty")
	}

	// Upstream error.
	if _, err := c.CollectTile(ctx, l, 4, 0, 0); err == nil || err.Error() != "test tile 4/0/0: HTTP 500" {
		t.Fatalf("err %v", err)
	}

	// No tmp files left behind; stats skip markers.
	st := c.DirStats(l)
	if st.Files != 1 || st.Bytes != int64(len("tile /2/1/3.png")) {
		t.Fatalf("stats %+v", st)
	}
}

func TestGetTileUsesCache(t *testing.T) {
	u := &upstream{}
	s := u.server(t)
	c := New(t.TempDir(), "ua")
	l := testLayer(s.URL, 1)
	l.ID = "test-get"
	Layers[l.ID] = l
	defer delete(Layers, l.ID)
	for i := 0; i < 3; i++ {
		b, err := c.GetTile(context.Background(), l.ID, 1, 1, 1)
		if err != nil || string(b) != "tile /1/1/1.png" {
			t.Fatal(b, err)
		}
	}
	if u.hits.Load() != 1 {
		t.Fatalf("hits %d", u.hits.Load())
	}
	if _, err := c.GetTile(context.Background(), "nope", 0, 0, 0); err == nil {
		t.Fatal("unknown layer")
	}
}

func TestSingleflightAndConcurrency(t *testing.T) {
	u := &upstream{delay: 30 * time.Millisecond}
	s := u.server(t)
	c := New(t.TempDir(), "ua")
	l := testLayer(s.URL, 2)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ { // same tile: one download
		wg.Add(1)
		go func() { defer wg.Done(); c.CollectTile(context.Background(), l, 5, 5, 5) }()
	}
	wg.Wait()
	if u.hits.Load() != 1 {
		t.Fatalf("same tile fetched %d times", u.hits.Load())
	}
	for i := 0; i < 8; i++ { // different tiles: at most 2 at once
		wg.Add(1)
		go func() { defer wg.Done(); c.CollectTile(context.Background(), l, 5, i, 0) }()
	}
	wg.Wait()
	if p := u.peak.Load(); p > 2 {
		t.Fatalf("peak concurrency %d", p)
	}
}

func TestValidAndTileXY(t *testing.T) {
	l := Layers["seascape"]
	if ValidTile(l, 3, 0, 0) || !ValidTile(l, 4, 15, 15) || ValidTile(l, 4, 16, 0) || ValidTile(l, 16, 0, 0) {
		t.Error("ValidTile")
	}
	if !ValidTileNumbers(l, 4, 15, 15) || ValidTileNumbers(l, 4.5, 1, 1) || ValidTileNumbers(l, 4, -1, 0) || ValidTileNumbers(l, 4, 1, 1e300) {
		t.Error("ValidTileNumbers")
	}
	if TileX(94, 8) != 194 || TileY(7, 8) != 123 || TileY(-11, 8) != 135 || TileY(-90, 3) != 7 {
		t.Errorf("tile xy %d %d %d", TileX(94, 8), TileY(7, 8), TileY(-11, 8))
	}
	if len(EmptyPNG) != 68 || !bytes.HasPrefix(EmptyPNG, []byte("\x89PNG")) {
		t.Error("EmptyPNG")
	}
	if len(OrderedLayers()) != 4 || OrderedLayers()[2].ID != "seascape-dem" {
		t.Error("order")
	}
}
