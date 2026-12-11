// Package config reads the server settings from the environment (port of server/src/config.ts).
package config

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// Rename is one "original=new" pair from RAMUS_RENAME_* / SHIP_ALERTS_CLIENT_MAP.
type Rename struct {
	From string
	To   string
}

type Ramus struct {
	APIURL          string
	Token           string
	IntervalMinutes float64
	Resolution      string // minute | hour
	Timezone        int    // 0, 7, 8 or 9
	BackfillHours   float64
	MaxDaysPerRun   float64
	PageSize        int
	QuotaReserve    float64
	RetentionDays   float64
	AssetIDs        []string
	RenameAssets    []Rename
	RenameCompanies []Rename
	// ReconcileDays: each night, days this many days ago are fetched again for data that arrived
	// late (1 = yesterday). Empty = off.
	ReconcileDays []int
}

type ShipAlerts struct {
	URL             string
	IntervalSeconds float64
	ClientMap       []Rename
}

type Tiles struct {
	CacheDir  string
	UserAgent string
}

type AssetWeather struct {
	IntervalMinutes float64
	LookbackHours   float64
}

// AIS is the recorder of other vessels (off while Provider is empty).
type AIS struct {
	Provider string // "" = off; "aisstream" = aisstream.io or a service speaking its protocol
	URL      string
	APIKey   string
	BBox     [4]float64 // south, west, north, east
}

// Voyage is the voyage builder.
type Voyage struct {
	IntervalMinutes float64 // 0 = off
	GapMinutes      float64 // silence while underway that counts as a gap
	// EtaIntervalMinutes: how often the learned-ETA job predicts and scores (0 = off).
	EtaIntervalMinutes float64
}

type Config struct {
	// Mode selects what the process runs: all (default: HTTP + every scheduler), backend (HTTP API
	// only, no schedulers), collector (collection schedulers + internal API) or alerts.
	Mode          string
	CollectorPort string // internal API port of the collector service (MODE=collector)
	AlertsPort    string // internal API port of the alert service (MODE=alerts)
	CollectorURL  string // base URL the backend / others use to reach the collector service
	AlertsURL     string // base URL the collector / backend use to reach the alert service
	// InternalToken, when set, is the shared bearer token of the internal collector and alert
	// APIs: they reject requests without it (except /health) and the clients send it.
	InternalToken string
	// Migrate: run handlers.Migrate at startup (MIGRATE=false skips it, for services running
	// under a role that does not own the tables).
	Migrate bool

	Port                        string
	DatabaseURL                 string
	CollectIntervalMinutes      float64
	FieldCollectIntervalMinutes float64
	ClientOrigin                string

	CapCountries        []string
	CapIntervalMinutes  float64
	CapMaxAgeHours      float64
	CapMaxFetchesPerRun int
	CapUserAgent        string

	Ramus        Ramus
	ShipAlerts   ShipAlerts
	Tiles        Tiles
	AssetWeather AssetWeather
	AIS          AIS
	Voyage       Voyage
}

// C is the loaded configuration. Call Load once at startup (it is also loaded lazily by Get).
var C *Config

func Get() *Config {
	if C == nil {
		Load()
	}
	return C
}

func Load() *Config {
	_ = godotenv.Load() // .env is optional, like "dotenv/config"

	tz := 7
	if n, err := strconv.Atoi(os.Getenv("RAMUS_TIMEZONE")); err == nil && slices.Contains([]int{0, 7, 8, 9}, n) {
		tz = n
	}
	resolution := "minute"
	if os.Getenv("RAMUS_RESOLUTION") == "hour" {
		resolution = "hour"
	}
	cacheDir, err := filepath.Abs(str("TILE_CACHE_DIR", "tile-cache"))
	if err != nil {
		cacheDir = str("TILE_CACHE_DIR", "tile-cache")
	}

	mode := strings.ToLower(strings.TrimSpace(str("MODE", "all")))

	C = &Config{
		Mode:          mode,
		CollectorPort: servicePort(mode, "collector", "COLLECTOR_PORT", "8091"),
		AlertsPort:    servicePort(mode, "alerts", "ALERTS_PORT", "8092"),
		CollectorURL:  strings.TrimRight(str("COLLECTOR_URL", "http://localhost:8091"), "/"),
		AlertsURL:     strings.TrimRight(str("ALERTS_URL", "http://localhost:8092"), "/"),
		InternalToken: strings.TrimSpace(os.Getenv("INTERNAL_TOKEN")),
		Migrate:       !slices.Contains([]string{"false", "0", "no", "off"}, strings.ToLower(strings.TrimSpace(os.Getenv("MIGRATE")))),

		Port:                        str("PORT", "4000"),
		DatabaseURL:                 str("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/open_meteo"),
		CollectIntervalMinutes:      num("COLLECT_INTERVAL_MINUTES", 60),
		FieldCollectIntervalMinutes: num("FIELD_COLLECT_INTERVAL_MINUTES", 180),
		ClientOrigin:                str("CLIENT_ORIGIN", "http://localhost:5173"),

		CapCountries:        list(str("CAP_COUNTRIES", "IDN,SGP,MYS,PHL,THA,VNM,BRN,TLS,PNG,AUS,IND,LKA,HKG,JPN,ARE,OMN"), true),
		CapIntervalMinutes:  num("CAP_INTERVAL_MINUTES", 10),
		CapMaxAgeHours:      num("CAP_MAX_AGE_HOURS", 72),
		CapMaxFetchesPerRun: int(num("CAP_MAX_FETCHES_PER_RUN", 150)),
		CapUserAgent:        str("CAP_USER_AGENT", "MentariLangit-CAP-ingester/1.0 (+https://github.com/; weather dashboard)"),

		Ramus: Ramus{
			APIURL:          strings.TrimRight(str("RAMUS_API_URL", "https://api.ramus.asia"), "/"),
			Token:           os.Getenv("RAMUS_API_TOKEN"),
			IntervalMinutes: num("RAMUS_INTERVAL_MINUTES", 10),
			Resolution:      resolution,
			Timezone:        tz,
			BackfillHours:   num("RAMUS_BACKFILL_HOURS", 24),
			MaxDaysPerRun:   num("RAMUS_MAX_DAYS_PER_RUN", 2),
			PageSize:        int(num("RAMUS_PAGE_SIZE", 100)),
			QuotaReserve:    num("RAMUS_QUOTA_RESERVE", 20),
			RetentionDays:   num("RAMUS_RETENTION_DAYS", 0), // 0 = keep forever; > 0 deletes older readings
			AssetIDs:        list(os.Getenv("RAMUS_ASSET_IDS"), false),
			RenameAssets:    ParseRenames(os.Getenv("RAMUS_RENAME_ASSETS")),
			RenameCompanies: ParseRenames(os.Getenv("RAMUS_RENAME_COMPANIES")),
			ReconcileDays:   days(strDefinedOK("RAMUS_RECONCILE_DAYS", "1,7")),
		},
		ShipAlerts: ShipAlerts{
			URL:             strDefinedOK("SHIP_ALERTS_URL", "http://35.247.148.206:7321/api/alerts"),
			IntervalSeconds: num("SHIP_ALERTS_INTERVAL_SECONDS", 60),
			ClientMap:       ParseRenames(os.Getenv("SHIP_ALERTS_CLIENT_MAP")),
		},
		Tiles: Tiles{
			CacheDir:  cacheDir,
			UserAgent: str("TILE_USER_AGENT", "MentariLangit/1.0 (weather and fleet map; tile cache)"),
		},
		AssetWeather: AssetWeather{
			IntervalMinutes: num("ASSET_WEATHER_INTERVAL_MINUTES", 30),
			LookbackHours:   num("ASSET_WEATHER_LOOKBACK_HOURS", 48),
		},
		AIS: AIS{
			Provider: strings.ToLower(strings.TrimSpace(os.Getenv("AIS_PROVIDER"))),
			URL:      str("AIS_URL", "wss://stream.aisstream.io/v0/stream"),
			APIKey:   os.Getenv("AIS_API_KEY"),
			BBox:     bbox(str("AIS_BBOX", ""), [4]float64{-9, 100, 5, 131}),
		},
		Voyage: Voyage{
			IntervalMinutes:    num("VOYAGE_INTERVAL_MINUTES", 5),
			GapMinutes:         num("VOYAGE_GAP_MINUTES", 30),
			EtaIntervalMinutes: num("ETA_LEARN_INTERVAL_MINUTES", 10),
		},
	}
	return C
}

// ParseRenames: "a=b; c=d" → [{a b} {c d}] (";" separated, so names may contain commas).
func ParseRenames(value string) []Rename {
	var out []Rename
	for _, pair := range strings.Split(value, ";") {
		from, to, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if from != "" && to != "" {
			out = append(out, Rename{From: from, To: to})
		}
	}
	return out
}

// servicePort is the listen port of an internal service: its own variable (COLLECTOR_PORT /
// ALERTS_PORT) when set; else, when MODE names that service, PORT (so a platform that injects
// PORT, like Railway, needs nothing extra); else def. MODE=all and MODE=backend keep PORT for the
// public API.
func servicePort(mode, service, key, def string) string {
	if v := str(key, ""); v != "" {
		return v
	}
	if mode == service {
		return str("PORT", def)
	}
	return def
}

// str mirrors `process.env.X ?? def`: an unset variable gives the default, but so does an empty one
// (an empty value is never a useful setting for these).
func str(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// strDefinedOK mirrors `process.env.X ?? def` exactly: a variable set to "" stays "" (used to disable a feature).
func strDefinedOK(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// num mirrors Number(process.env.X ?? def).
func num(key string, def float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok {
		return def
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return 0 // Number("") === 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0 // NaN: every interval check treats it as disabled
	}
	return f
}

// bbox parses "south,west,north,east"; def when it is missing or not a valid box.
func bbox(v string, def [4]float64) [4]float64 {
	parts := list(v, false)
	if len(parts) != 4 {
		return def
	}
	var b [4]float64
	for i, p := range parts {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return def
		}
		b[i] = f
	}
	if !(b[0] >= -90 && b[0] < b[2] && b[2] <= 90 && b[1] >= -180 && b[1] < b[3] && b[3] <= 180) {
		return def
	}
	return b
}

// days parses "1,7" into positive day counts; anything else in the list is ignored.
func days(v string) []int {
	var out []int
	for _, s := range list(v, false) {
		if n, err := strconv.Atoi(s); err == nil && n > 0 && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

func list(v string, upper bool) []string {
	out := []string{}
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if upper {
			s = strings.ToUpper(s)
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
