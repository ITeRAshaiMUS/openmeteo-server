package searoute

// Port of searoute-ts lib/restrictions.js.

// nativePassLabels are the passage names that appear as `properties.pass` on marnet features.
var nativePassLabels = map[string]bool{
	"suez": true, "panama": true, "gibraltar": true, "babelmandeb": true, "malacca": true,
	"dover": true, "kiel": true, "corinth": true, "bering": true, "magellan": true,
	"northwest": true, "northeast": true,
}

var passageAliases = map[string]string{"babalmandab": "babelmandeb"}

func canonicalizePassage(p string) string {
	if c, ok := passageAliases[p]; ok {
		return c
	}
	return p
}

// BBox is [minLon, minLat, maxLon, maxLat].
type BBox [4]float64

// PassageBBoxes mirrors PASSAGE_BBOXES: the regions used to report (and, for passages without a
// native `pass` label, to block) named canals and straits.
var PassageBBoxes = map[string][]BBox{
	"suez":        {{32.0, 29.5, 32.9, 31.5}},
	"panama":      {{-80.2, 8.85, -79.3, 9.45}},
	"gibraltar":   {{-5.95, 35.7, -5.2, 36.2}},
	"babelmandeb": {{42.9, 12.3, 43.6, 13.0}},
	"babalmandab": {{42.9, 12.3, 43.6, 13.0}},
	"bosporus":    {{28.9, 40.95, 29.25, 41.35}},
	"ormuz":       {{55.9, 26.0, 57.0, 27.2}},
	"malacca":     {{99.0, 1.0, 104.0, 6.0}},
	"sunda":       {{105.4, -6.7, 106.3, -5.7}},
	"dover":       {{1.0, 50.5, 2.0, 51.3}},
	"kiel":        {{9.0, 53.85, 10.05, 54.4}},
	"corinth":     {{22.8, 37.9, 23.1, 38.0}},
	"bering":      {{-171.0, 64.5, -167.0, 66.5}},
	"magellan":    {{-75.5, -54.5, -67.5, -52.0}},
	"cape_horn":   {{-68.0, -57.5, -65.0, -55.5}},
	"northwest":   {{-130.0, 66.0, -60.0, 80.0}},
	"northeast":   {{30.0, 68.0, 180.0, 82.0}},
}

// reportNames is the order passagesAlong tests passages in (babalmandab is input-only).
var reportNames = []string{
	"suez", "panama", "gibraltar", "babelmandeb", "bosporus", "ormuz", "malacca", "sunda",
	"dover", "kiel", "corinth", "bering", "magellan", "cape_horn", "northwest", "northeast",
}

// segmentIntersectsBbox is the exact Liang–Barsky segment-vs-bbox test.
func segmentIntersectsBbox(a, b [2]float64, bb BBox) bool {
	dx := b[0] - a[0]
	dy := b[1] - a[1]
	t0, t1 := 0.0, 1.0
	p := [4]float64{-dx, dx, -dy, dy}
	q := [4]float64{a[0] - bb[0], bb[2] - a[0], a[1] - bb[1], bb[3] - a[1]}
	for i := 0; i < 4; i++ {
		if p[i] == 0 {
			if q[i] < 0 {
				return false
			}
			continue
		}
		r := q[i] / p[i]
		if p[i] < 0 {
			if r > t1 {
				return false
			}
			if r > t0 {
				t0 = r
			}
		} else {
			if r < t0 {
				return false
			}
			if r < t1 {
				t1 = r
			}
		}
	}
	return true
}

func edgeIntersectsAny(a, b [2]float64, boxes []BBox) bool {
	for _, bb := range boxes {
		if segmentIntersectsBbox(a, b, bb) {
			return true
		}
	}
	return false
}

// passagesAlong lists the passages whose bboxes the route's segments touch, in discovery order.
func passagesAlong(coords [][2]float64) []string {
	hit := map[string]bool{}
	out := []string{}
	for i := range coords {
		a := coords[i]
		b := a
		if i+1 < len(coords) {
			b = coords[i+1]
		}
		for _, name := range reportNames {
			if hit[name] {
				continue
			}
			if edgeIntersectsAny(a, b, PassageBBoxes[name]) {
				hit[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}
