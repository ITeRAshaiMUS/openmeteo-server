package ports

// Import Indonesian ports and anchorages from Global Fishing Watch as geofences, each tagged with its
// UN/LOCODE and World Port Index entry where one matches.
//
// GFW publishes anchorages as S2 cells (about 0.5 km across) named with a port (label) and, sometimes,
// an anchorage (sublabel). Cells with the same names that lie close together become one zone: the outline
// around them plus a margin. A zone is a "port" when it matches a WPI port, a UN/LOCODE port or an
// Indonesian fisheries port list (KKP); otherwise, or when it's named as an anchorage, an "anchorage".

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/geo"
)

//go:embed data/*.csv
var dataFS embed.FS

const (
	// PublicGfwFile is the bundled public subset of GFW's anchorages (their curated names list,
	// github.com/GlobalFishingWatch/pipe-anchorages).
	PublicGfwFile = "gfw-anchorages-idn-public.csv"
	// LocodeFile is the bundled UN/LOCODE code list, Indonesian entries (github.com/datasets/un-locode).
	LocodeFile = "unlocode-id.csv"
)

// BundledFile returns one of the bundled data files (PublicGfwFile, LocodeFile).
func BundledFile(name string) ([]byte, error) { return dataFS.ReadFile("data/" + name) }

// Options are the import settings (ImportOptions).
type Options struct {
	// GfwFile is a GFW named anchorages CSV (full download). Default: the bundled public subset.
	GfwFile string
	// WpiFile is a World Port Index CSV/JSON. Default: download from NGA (skipped if that fails).
	WpiFile string
	// NoWpiDownload skips the WPI download (uses the copy saved by an earlier import, if any).
	NoWpiDownload bool
	// Log receives progress lines. Default: log.Printf("[ports] ...").
	Log func(msg string)
	// HTTPClient downloads the WPI. Default: http.DefaultClient.
	HTTPClient *http.Client
}

// Result is what an import did (ImportResult).
type Result struct {
	Ports      int     `json:"ports"`
	Anchorages int     `json:"anchorages"`
	Cells      int     `json:"cells"`
	WithLocode int     `json:"withLocode"`
	WithWpi    int     `json:"withWpi"`
	Removed    int64   `json:"removed"`
	GfwSource  string  `json:"gfwSource"`
	WpiSource  *string `json:"wpiSource"`
	WpiError   *string `json:"wpiError"`
}

type gfwCell struct {
	S2ID        string   `json:"s2id"`
	Lat         float64  `json:"lat"`
	Lon         float64  `json:"lon"`
	Visits      *float64 `json:"visits"`
	DriftRadius *float64 `json:"drift_radius"`
}

type gfwInfo struct {
	Label            string    `json:"label"`
	Sublabel         *string   `json:"sublabel"`
	LabelSource      *string   `json:"label_source"`
	CellCount        int       `json:"cell_count"`
	TotalVisits      *float64  `json:"total_visits"`
	UniqueVesselsMax *float64  `json:"unique_vessels_max"`
	TopDestination   *string   `json:"top_destination"`
	Cells            []gfwCell `json:"cells"`
}

func zoneGfw(z *Zone) gfwInfo {
	g := gfwInfo{Label: z.Label, CellCount: len(z.Cells), Cells: make([]gfwCell, len(z.Cells))}
	if z.Sublabel != "" {
		s := z.Sublabel
		g.Sublabel = &s
	}
	for i, c := range z.Cells {
		if g.LabelSource == nil && c.LabelSource != nil && *c.LabelSource != "" {
			g.LabelSource = c.LabelSource
		}
		if g.TopDestination == nil && c.TopDestination != nil && *c.TopDestination != "" {
			g.TopDestination = c.TopDestination
		}
		if c.TotalVisits != nil {
			if g.TotalVisits == nil {
				v := 0.0
				g.TotalVisits = &v
			}
			*g.TotalVisits += *c.TotalVisits
		}
		if c.UniqueVessels != nil && (g.UniqueVesselsMax == nil || *c.UniqueVessels > *g.UniqueVesselsMax) {
			v := *c.UniqueVessels
			g.UniqueVesselsMax = &v
		}
		g.Cells[i] = gfwCell{S2ID: c.S2ID, Lat: c.Lat, Lon: c.Lon, Visits: c.TotalVisits, DriftRadius: c.DriftRadius}
	}
	return g
}

// wpiNumberParam is the WPI number as an INTEGER parameter (whole numbers as int64).
func wpiNumberParam(p *WpiPort) any {
	if p == nil || p.Number == nil {
		return nil
	}
	if n := *p.Number; n == math.Trunc(n) && math.Abs(n) < 1<<53 {
		return int64(n)
	}
	return jsNumString(*p.Number)
}

// ImportPorts imports the GFW anchorages (bundled public subset or opts.GfwFile) as ports with
// geofences, matched against the bundled UN/LOCODE list and the World Port Index, in one transaction.
func ImportPorts(ctx context.Context, db *pgxpool.Pool, opts Options) (Result, error) {
	logf := opts.Log
	if logf == nil {
		logf = func(m string) { log.Printf("[ports] %s", m) }
	}
	var gfwText []byte
	var err error
	gfwName := PublicGfwFile
	gfwSource := "gfw-public"
	if opts.GfwFile != "" {
		gfwText, err = os.ReadFile(opts.GfwFile)
		gfwName = filepath.Base(opts.GfwFile)
		gfwSource = "gfw-full"
	} else {
		gfwText, err = BundledFile(PublicGfwFile)
	}
	if err != nil {
		return Result{}, err
	}
	cells := ParseGfw(string(gfwText), "IDN")
	if len(cells) == 0 {
		file := opts.GfwFile
		if file == "" {
			file = PublicGfwFile
		}
		return Result{}, fmt.Errorf("No Indonesian anchorages in %s", file)
	}
	logf(fmt.Sprintf("%d anchorage cells from %s", len(cells), gfwName))

	locText, err := BundledFile(LocodeFile)
	if err != nil {
		return Result{}, err
	}
	locodes := ParseLocodes(string(locText), "ID")
	logf(fmt.Sprintf("%d UN/LOCODE entries", len(locodes)))

	var wpi []WpiPort
	var wpiSource, wpiError *string
	if opts.WpiFile != "" || !opts.NoWpiDownload {
		ports, source, err := ReadWpi(ctx, opts.WpiFile, opts.HTTPClient)
		if err == nil {
			wpi = ports
			wpiSource = &source
			logf(fmt.Sprintf("%d Indonesian World Port Index entries from %s", len(wpi), source))
		} else {
			msg := err.Error()
			wpiError = &msg
			logf(fmt.Sprintf("World Port Index not loaded (%s)", msg))
		}
	}
	savedCopy := false
	if wpiSource == nil {
		// Use the copy saved by an earlier import, if there is one.
		rows, err := db.Query(ctx, `SELECT data, source FROM wpi_ports`)
		if err != nil {
			return Result{}, err
		}
		var saved []WpiPort
		var first string
		for rows.Next() {
			var data []byte
			var source string
			if err := rows.Scan(&data, &source); err != nil {
				rows.Close()
				return Result{}, err
			}
			var p WpiPort
			if err := json.Unmarshal(data, &p); err != nil {
				rows.Close()
				return Result{}, err
			}
			if len(saved) == 0 {
				first = source
			}
			saved = append(saved, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Result{}, err
		}
		if len(saved) > 0 {
			wpi = saved
			s := first + " (saved copy)"
			wpiSource = &s
			savedCopy = true
			logf(fmt.Sprintf("%d World Port Index entries from the saved copy", len(wpi)))
		}
	}

	zones := BuildZones(cells)
	sc := newScorer()
	result := Result{Cells: len(cells), GfwSource: gfwSource, WpiSource: wpiSource, WpiError: wpiError}

	tx, err := db.Begin(ctx)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // no-op after Commit

	if len(wpi) > 0 && !savedCopy && !strings.HasSuffix(*wpiSource, "(saved copy)") {
		if _, err := tx.Exec(ctx, `DELETE FROM wpi_ports`); err != nil {
			return Result{}, err
		}
		type savedRow struct {
			Number *float64 `json:"number"`
			Name   string   `json:"name"`
			Locode *string  `json:"locode"`
			Data   WpiPort  `json:"data"`
			Source string   `json:"source"`
		}
		list := make([]savedRow, len(wpi))
		for i, p := range wpi {
			list[i] = savedRow{p.Number, p.Name, p.Locode, p, *wpiSource}
		}
		js, err := json.Marshal(list)
		if err != nil {
			return Result{}, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO wpi_ports (number, name, locode, data, source)
			 SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(number int, name text, locode text, data jsonb, source text)`,
			string(js)); err != nil {
			return Result{}, err
		}
	}

	keys := make([]string, 0, len(zones))
	for _, z := range zones {
		c := sc.classify(z, wpi, locodes)
		gfw, err := json.Marshal(zoneGfw(z))
		if err != nil {
			return Result{}, err
		}
		ring := z.Outline()
		points := make([]geo.LatLon, len(ring))
		copy(points, ring)
		area := geo.RingAreaKm2(geo.FenceRing(geo.Shape{Kind: "polygon", Points: points}))
		var wpiRaw, wpiName any
		if c.Wpi != nil {
			raw, err := json.Marshal(c.Wpi.Raw)
			if err != nil {
				return Result{}, err
			}
			wpiRaw = string(raw)
			wpiName = c.Wpi.Name
		}
		var portID int64
		if err := tx.QueryRow(ctx,
			`INSERT INTO ports (key, name, category, country, lat, lon, locode, locode_name, locode_match, gfw, source, imported_at,
			                    wpi_number, wpi_name, wpi, wpi_match)
			 VALUES ($1, $2, $3, 'ID', $4, $5, $6, $7, $8, $9::jsonb, $10, now(), $11, $12, $13::jsonb, $14)
			 ON CONFLICT (key) DO UPDATE SET name = EXCLUDED.name, category = EXCLUDED.category, lat = EXCLUDED.lat, lon = EXCLUDED.lon,
			   locode = EXCLUDED.locode, locode_name = EXCLUDED.locode_name, locode_match = EXCLUDED.locode_match,
			   gfw = EXCLUDED.gfw, source = EXCLUDED.source, imported_at = now(),
			   wpi_number = EXCLUDED.wpi_number, wpi_name = EXCLUDED.wpi_name, wpi = EXCLUDED.wpi, wpi_match = EXCLUDED.wpi_match
			 RETURNING id`,
			z.Key, z.Name, c.Category, z.Centre[0], z.Centre[1], c.Locode, c.LocodeName, c.LocodeMatch,
			string(gfw), gfwSource, wpiNumberParam(c.Wpi), wpiName, wpiRaw, c.WpiMatch,
		).Scan(&portID); err != nil {
			return Result{}, err
		}
		keys = append(keys, z.Key)
		ringJSON, err := json.Marshal(ring)
		if err != nil {
			return Result{}, err
		}
		color := "#f59e0b"
		if c.Category == "port" {
			color = "#0ea5e9"
		}
		// The port's zone. Zones you've added to your list keep their own name, outline and settings.
		if _, err := tx.Exec(ctx,
			`INSERT INTO geofences (name, kind, points, color, notify, visible, listed, area_km2, port_id)
			 VALUES ($1, 'polygon', $2::jsonb, $3, false, true, false, $4, $5)
			 ON CONFLICT (port_id) DO UPDATE SET points = EXCLUDED.points, area_km2 = EXCLUDED.area_km2, name = EXCLUDED.name,
			   color = EXCLUDED.color, updated_at = now()
			 WHERE NOT geofences.listed`,
			z.Name, string(ringJSON), color, area, portID); err != nil {
			return Result{}, err
		}
		if c.Category == "port" {
			result.Ports++
		} else {
			result.Anchorages++
		}
		if c.Locode != nil {
			result.WithLocode++
		}
	}
	// Places no longer in the data: removed, unless you've added their zone to your list.
	tag, err := tx.Exec(ctx,
		`DELETE FROM ports p WHERE NOT (p.key = ANY($1::text[]))
		   AND NOT EXISTS (SELECT 1 FROM geofences g WHERE g.port_id = p.id AND g.listed)`, keys)
	if err != nil {
		return Result{}, err
	}
	result.Removed = tag.RowsAffected()
	if err := tx.QueryRow(ctx, `SELECT count(*)::int n FROM ports WHERE wpi IS NOT NULL`).Scan(&result.WithWpi); err != nil {
		return Result{}, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO port_imports (gfw_source, gfw_file, cells, ports, anchorages, with_locode, with_wpi, wpi_source, wpi_error)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		gfwSource, gfwName, len(cells), result.Ports, result.Anchorages, result.WithLocode, result.WithWpi, wpiSource, wpiError); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Result{}, err
	}
	msg := fmt.Sprintf("%d ports, %d anchorages · %d with a UN/LOCODE · %d with WPI details",
		result.Ports, result.Anchorages, result.WithLocode, result.WithWpi)
	if result.Removed > 0 {
		msg += fmt.Sprintf(" · %d removed", result.Removed)
	}
	logf(msg)
	return result, nil
}

// ImportPortsIfEmpty imports the bundled public data on first start, so the layer has something to
// show. An import failure is logged, not returned; only the initial count query can fail.
func ImportPortsIfEmpty(ctx context.Context, db *pgxpool.Pool) error {
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*)::int n FROM ports`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if _, err := ImportPorts(ctx, db, Options{}); err != nil {
		log.Printf("[ports] import failed: %s", err.Error())
	}
	return nil
}
