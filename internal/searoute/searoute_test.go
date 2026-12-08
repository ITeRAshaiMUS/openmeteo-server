package searoute

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// golden.json is produced by testdata/gen_golden.mjs with searoute-ts itself, using the options
// server/src/ramus/eta.ts passes (marnet-20km, nauticalmiles, returnPassages, 250 km snap).
type goldenCase struct {
	Name         string     `json:"name"`
	From         [2]float64 `json:"from"`
	To           [2]float64 `json:"to"`
	Restrictions []string   `json:"restrictions"`
	Result       *struct {
		Coordinates       [][2]float64 `json:"coordinates"`
		Length            float64      `json:"length"`
		Units             string       `json:"units"`
		Passages          []string     `json:"passages"`
		OriginSnapKm      float64      `json:"originSnapKm"`
		DestinationSnapKm float64      `json:"destinationSnapKm"`
		GreatCircleLength float64      `json:"greatCircleLength"`
		DetourRatio       float64      `json:"detourRatio"`
		BBox              BBox         `json:"bbox"`
	} `json:"result"`
	Error *struct {
		Kind       string  `json:"kind"`
		Side       string  `json:"side"`
		DistanceKm float64 `json:"distanceKm"`
		Message    string  `json:"message"`
	} `json:"error"`
}

func loadGolden(t *testing.T) []goldenCase {
	t.Helper()
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct{ Cases []goldenCase }
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g.Cases
}

func relClose(a, b, tol float64) bool {
	if a == b {
		return true
	}
	return math.Abs(a-b) <= tol*math.Max(math.Abs(a), math.Abs(b))
}

func etaOptions(c goldenCase) Options {
	return Options{Units: "nauticalmiles", ReturnPassages: true, MaxSnapDistanceKm: 250, Restrictions: c.Restrictions}
}

func TestGolden(t *testing.T) {
	for _, c := range loadGolden(t) {
		t.Run(c.Name, func(t *testing.T) {
			r, err := SeaRoute(c.From, c.To, etaOptions(c))
			if c.Error != nil {
				switch c.Error.Kind {
				case "snap":
					var se *SnapFailedError
					if !errors.As(err, &se) || !errors.Is(err, ErrSnapFailed) {
						t.Fatalf("want SnapFailedError, got %v", err)
					}
					if se.Side != c.Error.Side || !relClose(se.DistanceKm, c.Error.DistanceKm, 1e-9) {
						t.Errorf("snap error %s %v, want %s %v", se.Side, se.DistanceKm, c.Error.Side, c.Error.DistanceKm)
					}
				case "noroute":
					if !errors.Is(err, ErrNoRoute) {
						t.Fatalf("want NoRouteError, got %v", err)
					}
				}
				if err != nil && err.Error() != c.Error.Message {
					t.Errorf("message %q, want %q", err.Error(), c.Error.Message)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := c.Result
			if !slices.Equal(r.Coordinates, want.Coordinates) {
				t.Fatalf("coordinates differ: got %d pts, want %d\n got %v\nwant %v", len(r.Coordinates), len(want.Coordinates), r.Coordinates, want.Coordinates)
			}
			if !relClose(r.Length, want.Length, 1e-12) {
				t.Errorf("length %.15g, want %.15g", r.Length, want.Length)
			}
			if r.Units != want.Units {
				t.Errorf("units %s", r.Units)
			}
			if !slices.Equal(r.Passages, want.Passages) {
				t.Errorf("passages %v, want %v", r.Passages, want.Passages)
			}
			for _, p := range [][3]float64{
				{r.OriginSnapKm, want.OriginSnapKm}, {r.DestinationSnapKm, want.DestinationSnapKm},
				{r.GreatCircleLength, want.GreatCircleLength}, {r.DetourRatio, want.DetourRatio},
			} {
				if !relClose(p[0], p[1], 1e-12) {
					t.Errorf("property %v, want %v", p[0], p[1])
				}
			}
			if r.BBox != want.BBox {
				t.Errorf("bbox %v, want %v", r.BBox, want.BBox)
			}
		})
	}
}

func TestConcurrent(t *testing.T) {
	cases := loadGolden(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, c := range cases {
				r, err := SeaRoute(c.From, c.To, etaOptions(c))
				if c.Result != nil && (err != nil || !slices.Equal(r.Coordinates, c.Result.Coordinates)) {
					t.Errorf("%s: concurrent result differs (%v)", c.Name, err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestPorts(t *testing.T) {
	ps := Ports()
	if len(ps) != 1610 || len(PortList()) != 1610 {
		t.Fatalf("got %d ports / %d entries", len(ps), len(PortList()))
	}
	if l := PortList(); l[0].Code != "AEAJM" || l[0].Name != "Ajman" || l[0].Country != "United Arab Emirates" || l[0].Coordinates != [2]float64{55.513643, 25.405217} {
		t.Errorf("first port %+v", l[0])
	}
}

func TestUnknownPassage(t *testing.T) {
	if _, err := SeaRoute([2]float64{106.83, -6.1}, [2]float64{103.85, 1.26}, Options{Restrictions: []string{"nope"}}); err == nil {
		t.Fatal("want error")
	}
}

// TestInitCost logs the one-time cost (run with -v; meaningful only as the first test run alone:
// go test -run TestInitCost -v ./internal/searoute).
func TestInitCost(t *testing.T) {
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	t0 := time.Now()
	Warm()
	el := time.Since(t0)
	runtime.GC()
	runtime.ReadMemStats(&m1)
	t.Logf("Warm: %v, live heap %+.1f MiB", el, float64(int64(m1.HeapAlloc)-int64(m0.HeapAlloc))/(1<<20))
}

func BenchmarkSeaRoute(b *testing.B) {
	Warm()
	cases := []struct{ from, to [2]float64 }{
		{[2]float64{106.83, -6.1}, [2]float64{103.85, 1.26}},
		{[2]float64{103.85, 1.26}, [2]float64{4.0, 51.95}},
	}
	for _, c := range cases {
		b.Run("", func(b *testing.B) {
			for b.Loop() {
				if _, err := SeaRoute(c.from, c.to, Options{ReturnPassages: true, MaxSnapDistanceKm: 250}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestSnapPruning checks the pruned nearest-line search against the plain scan the JS does.
func TestSnapPruning(t *testing.T) {
	if testing.Short() {
		t.Skip("brute-force scan")
	}
	n := loadNetwork()
	seed := uint32(7)
	rnd := func() float64 { seed = seed*1103515245 + 12345; return float64(seed) / 4294967296 }
	for i := 0; i < 300; i++ {
		var p [2]float64
		if i%2 == 0 { // near a random network vertex, the realistic case
			f := n.feats[int(rnd()*float64(len(n.feats)))]
			c := f.coords[0]
			p = [2]float64{c[0] + (rnd()-0.5)*0.5, c[1] + (rnd()-0.5)*0.5}
		} else {
			p = [2]float64{rnd()*360 - 180, rnd()*170 - 85}
		}
		bestIdx, best := -1, math.Inf(1)
		for j := range n.feats {
			if d := pointToLineDistanceKm(p, n.feats[j].coords); d < best {
				best, bestIdx = d, j
			}
		}
		var want [2]float64
		vbest := math.Inf(1)
		for _, c := range n.feats[bestIdx].coords {
			if d := distanceKm(p, c); d < vbest {
				vbest, want = d, c
			}
		}
		got, km, err := snap(n, p, "origin", 0)
		if err != nil || got != want || km != vbest {
			t.Fatalf("%v: got %v %v %v, want %v %v", p, got, km, err, want, vbest)
		}
	}
}
