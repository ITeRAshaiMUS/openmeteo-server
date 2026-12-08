package waterrouter

// Goldens from the original waterRouter.ts (testdata/gen_synth.mts, run with tsx against the TS
// server with fetch mocked to serve a synthetic terrarium world; the tiles it asked for are in
// testdata/synth). Real Seascape tiles: TestRealTilesDecode (opt-in, see there).

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"strconv"

	"golang.org/x/image/webp"
	"math"
	"os"
	"path/filepath"
	"testing"
)

type goldRoute struct {
	Path       []LonLat   `json:"path"`
	Approach   [][]LonLat `json:"approach"`
	Zoom       int        `json:"zoom"`
	CellMeters float64    `json:"cellMeters"`
}

type synthGold struct {
	Routes []struct {
		From     LonLat     `json:"from"`
		To       LonLat     `json:"to"`
		MinDepth float64    `json:"minDepth"`
		Pad      float64    `json:"pad"`
		Result   *goldRoute `json:"result"`
	} `json:"routes"`
	Legs []struct {
		A        LonLat  `json:"a"`
		B        LonLat  `json:"b"`
		MinDepth float64 `json:"minDepth"`
		Z        int     `json:"z"`
		Hit      *LonLat `json:"hit"`
	} `json:"legs"`
	Terrarium [][4]float64 `json:"terrarium"`
	Hypot     [][3]float64 `json:"hypot"`
}

func loadSynth(t *testing.T) synthGold {
	t.Helper()
	f, err := os.Open("testdata/synth.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var g synthGold
	if err := json.NewDecoder(zr).Decode(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

// UseSynthTiles points the router at the synthetic test world (also used by internal/eta tests).
func useSynthTiles(t *testing.T) {
	t.Helper()
	SetTileSource(DirTileSource("testdata/synth"))
	t.Cleanup(func() { SetTileSource(DirTileSource("testdata/synth")) })
}

const coordTol = 1e-9

func sameLL(a, b LonLat) bool {
	return math.Abs(a[0]-b[0]) <= coordTol && math.Abs(a[1]-b[1]) <= coordTol
}

func samePath(a, b []LonLat) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !sameLL(a[i], b[i]) {
			return false
		}
	}
	return true
}

func TestTerrariumGolden(t *testing.T) {
	g := loadSynth(t)
	if len(g.Terrarium) == 0 {
		t.Fatal("no terrarium cases")
	}
	for _, c := range g.Terrarium {
		if got := terrarium(uint8(c[0]), uint8(c[1]), uint8(c[2])); float64(got) != c[3] {
			t.Fatalf("terrarium(%v,%v,%v) = %d, want %v", c[0], c[1], c[2], got, c[3])
		}
	}
}

func TestJSHypotGolden(t *testing.T) {
	for _, c := range loadSynth(t).Hypot {
		if got := jsHypot(c[0], c[1]); got != c[2] {
			t.Fatalf("hypot(%v, %v) = %v, want %v", c[0], c[1], got, c[2])
		}
	}
}

func TestWaterRouteSynthGolden(t *testing.T) {
	useSynthTiles(t)
	g := loadSynth(t)
	ctx := context.Background()
	for i, c := range g.Routes {
		got, err := WaterRoute(ctx, c.From, c.To, Options{MinDepth: c.MinDepth, Pad: c.Pad})
		if err != nil {
			t.Fatalf("route %d: %v", i, err)
		}
		want := c.Result
		if (got == nil) != (want == nil) {
			t.Fatalf("route %d: got %v, want %v", i, got, want)
		}
		if got == nil {
			continue
		}
		if got.Zoom != want.Zoom || got.CellMeters != want.CellMeters || !samePath(got.Path, want.Path) || len(got.Approach) != len(want.Approach) {
			t.Fatalf("route %d:\n got %+v\nwant %+v", i, *got, *want)
		}
		for k := range got.Approach {
			if !samePath(got.Approach[k], want.Approach[k]) {
				t.Fatalf("route %d approach %d: got %v want %v", i, k, got.Approach[k], want.Approach[k])
			}
		}
	}
}

func TestLegBlockedSynthGolden(t *testing.T) {
	useSynthTiles(t)
	ctx := context.Background()
	for i, c := range loadSynth(t).Legs {
		got, err := LegBlockedZ(ctx, c.A, c.B, c.MinDepth, c.Z)
		if err != nil {
			t.Fatalf("leg %d: %v", i, err)
		}
		if (got == nil) != (c.Hit == nil) || (got != nil && !sameLL(*got, *c.Hit)) {
			t.Fatalf("leg %d: got %v, want %v", i, got, c.Hit)
		}
	}
}

func TestMissingTileIsUnknownWater(t *testing.T) {
	if passable(nil, 5, 3) != 2 {
		t.Fatal("missing tile should be unknown-depth water")
	}
	e := Elev{2, 1, 0, -3, -10}
	want := []uint8{0, 0, 2, 0, 1, 0} // index 5 is past the end (undefined in the TS) → blocked
	for i, w := range want {
		if got := passable(e, i, 5); got != w {
			t.Errorf("passable(%d) = %d, want %d", i, got, w)
		}
	}
}

// Small synthetic grid: A* + string pulling by hand-checked expectations (the full pipeline is
// compared with the TS above).
func TestSearchSmallGrid(t *testing.T) {
	const W, H = 12, 8
	rows := []string{
		"............",
		"............",
		"....#.......",
		"....#.......",
		"....#.......",
		"....#.......",
		"....#.......",
		"....#.......",
	}
	grid := make([]uint8, W*H)
	for y, r := range rows {
		for x, ch := range r {
			if ch == '.' {
				grid[y*W+x] = 1
			}
		}
	}
	near := coastDistance(grid, W, H)
	res := search(grid, near, W, H, 1, 6, 9, 6)
	if res == nil {
		t.Fatal("no route")
	}
	// The path must go around the wall's top (row 0 or 1) and never cut the corner at (4,2).
	for k := 1; k < len(res.cells); k++ {
		a, b := int(res.cells[k-1]), int(res.cells[k])
		ax, ay, bx, by := a%W, a/W, b%W, b/W
		if absInt(ax-bx) > 1 || absInt(ay-by) > 1 {
			t.Fatalf("non-adjacent step %v", res.cells)
		}
		if ax != bx && ay != by && (grid[ay*W+bx] == 0 || grid[by*W+ax] == 0) {
			t.Fatalf("corner cut at step %d", k)
		}
		if grid[b] == 0 {
			t.Fatalf("path through land")
		}
	}
	turns := pull(grid, near, W, res.cells)
	if turns[0] != res.cells[0] || turns[len(turns)-1] != res.goal || len(turns) < 3 {
		t.Fatalf("turns %v", turns)
	}
	for k := 1; k < len(turns); k++ {
		if !lineClear(grid, near, W, turns[k-1], turns[k]) {
			t.Fatalf("pulled leg %d not clear", k)
		}
	}
	// Walled off completely: no route.
	for y := 0; y < H; y++ {
		grid[y*W+4] = 0
	}
	if search(grid, coastDistance(grid, W, H), W, H, 1, 6, 9, 6) != nil {
		t.Fatal("route through a wall")
	}
}

// TestRealTilesDecode compares DecodeTerrarium with sharp's raw output on real Seascape tiles.
// Opt-in: WATERROUTER_REAL_TILES=<tile cache>/seascape-dem and WATERROUTER_SHARP_DIR=<dir with
// z_x_y.raw / .ch / .i8 written by sharp> (see the ETA porting notes).
func TestRealTilesDecode(t *testing.T) {
	tilesDir, sharpDir := os.Getenv("WATERROUTER_REAL_TILES"), os.Getenv("WATERROUTER_SHARP_DIR")
	if tilesDir == "" || sharpDir == "" {
		t.Skip("WATERROUTER_REAL_TILES / WATERROUTER_SHARP_DIR not set")
	}
	files, _ := filepath.Glob(filepath.Join(sharpDir, "*.i8"))
	if len(files) == 0 {
		t.Fatal("no sharp dumps")
	}
	for _, f := range files {
		base := filepath.Base(f[:len(f)-3])
		var z, x, y int
		if _, err := fmt.Sscanf(base, "%d_%d_%d", &z, &x, &y); err != nil {
			t.Fatal(err)
		}
		buf, err := os.ReadFile(filepath.Join(tilesDir, strconv.Itoa(z), strconv.Itoa(x), strconv.Itoa(y)+".webp"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeTerrarium(buf)
		if err != nil {
			t.Fatal(err)
		}
		// Raw channels as sharp gives them (no colour conversion; alpha, when sharp keeps it, ignored).
		img, err := webp.Decode(bytes.NewReader(buf))
		if err != nil {
			t.Fatal(err)
		}
		m, ok := img.(*image.NRGBA)
		if !ok {
			t.Fatalf("%s: decoded as %T", base, img)
		}
		raw, _ := os.ReadFile(filepath.Join(sharpDir, base+".raw"))
		chb, _ := os.ReadFile(filepath.Join(sharpDir, base+".ch"))
		ch, _ := strconv.Atoi(string(chb))
		for i := 0; i < len(got); i++ {
			for c := 0; c < min(ch, 4); c++ {
				if m.Pix[4*i+c] != raw[ch*i+c] {
					t.Fatalf("%s pixel %d channel %d: %d, sharp %d", base, i, c, m.Pix[4*i+c], raw[ch*i+c])
				}
			}
		}
		want, _ := os.ReadFile(f)
		if len(got) != len(want) {
			t.Fatalf("%s: %d pixels, want %d", base, len(got), len(want))
		}
		for i := range want {
			if got[i] != int8(want[i]) {
				t.Fatalf("%s pixel %d: %d, want %d", base, i, got[i], int8(want[i]))
			}
		}
	}
	t.Logf("%d real tiles decode identically to sharp", len(files))
}
