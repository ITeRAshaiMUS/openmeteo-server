package cap

// Which CAP feeds to ingest (port of cap/feeds.ts).
//
//   - Fixed feeds: BMKG (Indonesia nowcasts) and GDACS (tropical cyclones only).
//   - Country feeds discovered from the WMO Register of Alerting Authorities for the countries
//     selected in the app (stored in app_settings; CAP_COUNTRIES is the default). One official
//     feed per authority, English preferred. The register is re-read once a day.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"openmeteo-server/internal/config"
)

// FeedConfig is one feed to poll.
type FeedConfig struct {
	ID      string // stable slug, used as the DB key
	Name    string
	URL     string
	Country string // ISO-3; "" for none (NULL)
	Source  string // fixed | wmo-register
	// Minutes between polls (big/slow-changing feeds can be polled less often).
	IntervalMinutes float64
	// Keep only some alerts from this feed (e.g. GDACS: cyclones); nil keeps all.
	Keep func(*NormalizedAlert) bool
}

const (
	registerURL = "https://alertingauthority.wmo.int/rss.xml"
	registerTTL = 24 * time.Hour
)

var cycloneRE = regexp.MustCompile(`(?i)tropical cyclone|typhoon|hurricane`)

func isCyclone(a *NormalizedAlert) bool {
	return a.Parameters["eventtype"] == "TC" || cycloneRE.MatchString(a.Event)
}

// FixedFeeds are always configured (BMKG only when Indonesia is selected).
func FixedFeeds() []FeedConfig {
	minutes := config.Get().CapIntervalMinutes
	return []FeedConfig{
		{
			ID:              "bmkg-nowcast-en",
			Name:            "BMKG (Indonesia) weather nowcasts",
			URL:             "https://www.bmkg.go.id/alerts/nowcast/en/rss.xml",
			Country:         "IDN",
			Source:          "fixed",
			IntervalMinutes: minutes,
		},
		{
			// RSS with full CAP alerts embedded in each item (~7 MB), so polled less often.
			ID:              "gdacs-cyclones",
			Name:            "GDACS tropical cyclones",
			URL:             "https://www.gdacs.org/xml/gdacs_cap.xml",
			Source:          "fixed",
			IntervalMinutes: math.Max(30, minutes),
			Keep:            isCyclone,
		},
	}
}

type registerFeed struct {
	FeedConfig
	CountryName string
}

// Every country's official feed from the register (filtered by the selection at call time), plus
// every register country's name (some have no CAP feed published yet), in register order.
type register struct {
	at        time.Time
	feeds     []registerFeed
	codes     []string
	countries map[string]string
}

var (
	registerMu    sync.Mutex
	registerCache *register
)

var (
	slugSchemeRE = regexp.MustCompile(`^https?://`)
	slugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)
	iso3RE       = regexp.MustCompile(`^[A-Z]{3}$`)
	enLangRE     = regexp.MustCompile(`(?i)^en`)
	httpURLRE    = regexp.MustCompile(`^https?://`)
	nowcastRE    = regexp.MustCompile(`nowcast`)
)

func slug(s string) string {
	s = slugNonAlnum.ReplaceAllString(slugSchemeRE.ReplaceAllString(strings.ToLower(s), ""), "-")
	s = strings.TrimPrefix(strings.TrimSuffix(s, "-"), "-")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func hostOf(u string) (string, bool) {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return "", false
	}
	return strings.ToLower(p.Host), true
}

// loadRegister reads the WMO register (cached for a day).
func loadRegister(ctx context.Context) (*register, error) {
	registerMu.Lock()
	cached := registerCache
	registerMu.Unlock()
	if cached != nil && time.Since(cached.at) < registerTTL {
		return cached, nil
	}

	status, _, body, err := httpGet(ctx, registerURL, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("WMO register: HTTP %d", status)
	}
	doc, err := ParseXML(body)
	if err != nil {
		return nil, err
	}

	fixedHosts := map[string]bool{}
	for _, f := range FixedFeeds() {
		if h, ok := hostOf(f.URL); ok {
			fixedHosts[h] = true
		}
	}
	reg := &register{at: time.Now(), feeds: []registerFeed{}, countries: map[string]string{}}
	minutes := config.Get().CapIntervalMinutes

	for _, it := range doc.One("rss").One("channel").All("item") {
		country := it.ChildText("countrycode")
		if !iso3RE.MatchString(country) {
			continue
		}
		title := it.ChildText("title")
		head, rest, hasColon := strings.Cut(title, ":")
		countryName := or(strings.TrimSpace(head), country)
		if _, seen := reg.countries[country]; !seen {
			reg.codes = append(reg.codes, country)
		}
		reg.countries[country] = countryName

		type entry struct{ url, lang string }
		var entries []entry
		for _, f := range it.All("capAlertFeed") {
			entries = append(entries, entry{url: f.Text(), lang: f.Attr("lang")})
		}
		// One feed per authority: English if offered, else the first listed.
		var chosen *entry
		for i := range entries {
			if enLangRE.MatchString(entries[i].lang) {
				chosen = &entries[i]
				break
			}
		}
		if chosen == nil && len(entries) > 0 {
			chosen = &entries[0]
		}
		if chosen == nil || chosen.url == "" || !httpURLRE.MatchString(chosen.url) {
			continue
		}
		host, ok := hostOf(chosen.url)
		if !ok {
			continue
		}
		// Skip authorities already covered by a fixed feed (e.g. BMKG nowcasts).
		if fixedHosts[host] && nowcastRE.MatchString(chosen.url) {
			continue
		}
		authority := title
		if hasColon {
			authority = or(strings.TrimSpace(rest), title)
		}
		reg.feeds = append(reg.feeds, registerFeed{
			FeedConfig: FeedConfig{
				ID:              slug(chosen.url),
				Name:            fmt.Sprintf("%s (%s)", authority, country),
				URL:             chosen.url,
				Country:         country,
				Source:          "wmo-register",
				IntervalMinutes: minutes,
			},
			CountryName: countryName,
		})
	}

	registerMu.Lock()
	registerCache = reg
	registerMu.Unlock()
	return reg, nil
}

// --- Selected countries (chosen in the app; defaults to CAP_COUNTRIES) -------

const settingsKey = "cap_countries"

// SelectedCountries returns the monitored ISO-3 countries (app_settings, default CAP_COUNTRIES).
func SelectedCountries(ctx context.Context, db *pgxpool.Pool) ([]string, error) {
	var raw []byte
	err := db.QueryRow(ctx, `SELECT value FROM app_settings WHERE key = $1`, settingsKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return slices.Clone(config.Get().CapCountries), nil
	}
	if err != nil {
		return nil, err
	}
	codes := []string{}
	if err := json.Unmarshal(raw, &codes); err != nil {
		return nil, fmt.Errorf("app_settings %s: %w", settingsKey, err)
	}
	if codes == nil {
		codes = []string{}
	}
	return codes, nil
}

// SaveSelectedCountries stores the cleaned (trimmed, upper-case, ISO-3, unique, sorted) list.
func SaveSelectedCountries(ctx context.Context, db *pgxpool.Pool, codes []string) ([]string, error) {
	clean := []string{}
	for _, c := range codes {
		c = strings.ToUpper(strings.TrimSpace(c))
		if iso3RE.MatchString(c) && !slices.Contains(clean, c) {
			clean = append(clean, c)
		}
	}
	slices.Sort(clean)
	b, _ := json.Marshal(clean)
	_, err := db.Exec(ctx,
		`INSERT INTO app_settings (key, value) VALUES ($1, $2::jsonb)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		settingsKey, string(b))
	if err != nil {
		return nil, err
	}
	return clean, nil
}

// Country is one monitorable country.
type Country struct {
	Code  string   `json:"code"`
	Name  string   `json:"name"`
	Feeds []string `json:"feeds"`
}

var countrySuffixRE = regexp.MustCompile(`\s*\([A-Z]{3}\)$`)

// AvailableCountries lists every country in the WMO register (Feeds is empty where no CAP feed is
// published yet; they're picked up automatically once one appears), plus BMKG, sorted by name.
// registerError is nil unless the register could not be read.
func AvailableCountries(ctx context.Context) (countries []Country, registerError *string) {
	var order []string
	byCode := map[string]*Country{}
	add := func(c *Country) {
		if _, ok := byCode[c.Code]; !ok {
			order = append(order, c.Code)
		}
		byCode[c.Code] = c
	}
	for _, f := range FixedFeeds() {
		if f.Country != "" {
			name := f.Country
			if f.Country == "IDN" {
				name = "Indonesia"
			}
			add(&Country{Code: f.Country, Name: name, Feeds: []string{f.Name}})
		}
	}
	if reg, err := loadRegister(ctx); err != nil {
		msg := err.Error()
		registerError = &msg
	} else {
		for _, code := range reg.codes {
			if _, ok := byCode[code]; !ok {
				add(&Country{Code: code, Name: reg.countries[code], Feeds: []string{}})
			}
		}
		for _, f := range reg.feeds {
			entry, ok := byCode[f.Country]
			if !ok {
				entry = &Country{Code: f.Country, Name: f.CountryName, Feeds: []string{}}
				add(entry)
			}
			entry.Name = f.CountryName
			entry.Feeds = append(entry.Feeds, countrySuffixRE.ReplaceAllString(f.Name, ""))
		}
	}
	countries = make([]Country, 0, len(order))
	for _, code := range order {
		countries = append(countries, *byCode[code])
	}
	col := collate.New(language.Und) // localeCompare
	slices.SortStableFunc(countries, func(a, b Country) int { return col.CompareString(a.Name, b.Name) })
	return countries, registerError
}

// AllFeeds returns the feeds to ingest for the selected countries (GDACS, which has no country,
// always runs). If the register can't be read, the last cached register feeds are used and
// registerError says why.
func AllFeeds(ctx context.Context, db *pgxpool.Pool) (feeds []FeedConfig, registerError *string, err error) {
	codes, err := SelectedCountries(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	feeds = []FeedConfig{}
	for _, f := range FixedFeeds() {
		if f.Country == "" || slices.Contains(codes, f.Country) {
			feeds = append(feeds, f)
		}
	}
	var regFeeds []registerFeed
	reg, rerr := loadRegister(ctx)
	if rerr != nil {
		msg := rerr.Error()
		registerError = &msg
		registerMu.Lock()
		if registerCache != nil {
			regFeeds = registerCache.feeds
		}
		registerMu.Unlock()
	} else {
		regFeeds = reg.feeds
	}
	for _, f := range regFeeds {
		if slices.Contains(codes, f.Country) {
			feeds = append(feeds, f.FeedConfig)
		}
	}
	return feeds, registerError, nil
}

// --- HTTP ----------------------------------------------------------------------

var httpClient = &http.Client{}

// httpGet fetches url with the CAP user agent. The body is read only for 2xx responses; timeout
// covers the whole request including the body (like AbortSignal.timeout).
func httpGet(ctx context.Context, u string, headers map[string]string, timeout time.Duration) (status int, header http.Header, body []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("User-Agent", config.Get().CapUserAgent)
	req.Header.Set("Accept", "application/xml, text/xml, */*")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode <= 299 {
		body, err = readAll(res)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	return res.StatusCode, res.Header, body, nil
}
