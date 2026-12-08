// Package store holds the notification storage shared by the zones, ship-alert and asset-fence code
// (the parts of notifications.ts other modules import): inserting a notification, the claim-once
// notify_seen markers and the notify_settings stored in app_settings. It imports only pgx and the
// standard library, so internal/notify, internal/geofence and the RAMUS packages can all use it
// without import cycles.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is what the helpers need: a *pgxpool.Pool, *pgx.Conn or pgx.Tx.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// --- Notifications ------------------------------------------------------------------------------

// NewNotification is notifications.ts NewNotification; nil pointers are stored as NULL.
type NewNotification struct {
	Kind       string
	Title      string
	Body       *string
	Severity   *string
	Color      *string
	Lat        *float64
	Lon        *float64
	FenceID    *int
	LocationID *int
}

// InsertNotification adds one notification to the bell history (title cut to 200 and body to 1000
// UTF-16 code units, like String.prototype.slice).
func InsertNotification(ctx context.Context, db DB, n NewNotification) error {
	var body any
	if n.Body != nil {
		body = SliceUTF16(*n.Body, 1000)
	}
	_, err := db.Exec(ctx,
		`INSERT INTO notifications (kind, title, body, severity, color, lat, lon, fence_id, location_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		n.Kind, SliceUTF16(n.Title, 200), body, n.Severity, n.Color, n.Lat, n.Lon, n.FenceID, n.LocationID)
	return err
}

// SliceUTF16 is s.slice(0, n) in JavaScript: the first n UTF-16 code units. A surrogate pair cut in
// half leaves a lone surrogate in JS, which node-pg sends as U+FFFD; the same happens here.
func SliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			if units < n { // half of a pair fits
				return s[:i] + string(utf8.RuneError)
			}
			return s[:i]
		}
		units += w
	}
	return s
}

// LenUTF16 is a JavaScript string's .length.
func LenUTF16(s string) int { return len(utf16.Encode([]rune(s))) }

// --- notify_seen ----------------------------------------------------------------------------------

// ClaimNew returns the keys not announced before and marks them announced (notifications.ts claimNew).
func ClaimNew(ctx context.Context, db DB, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx, `INSERT INTO notify_seen (key) SELECT unnest($1::text[]) ON CONFLICT DO NOTHING RETURNING key`, keys)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, k := range list {
		out[k] = true
	}
	return out, nil
}

// ClaimOne is `(await claimNew([key])).size > 0`.
func ClaimOne(ctx context.Context, db DB, key string) (bool, error) {
	got, err := ClaimNew(ctx, db, []string{key})
	return len(got) > 0, err
}

// Rearm forgets an announced key so it can be announced again.
func Rearm(ctx context.Context, db DB, key string) error {
	_, err := db.Exec(ctx, `DELETE FROM notify_seen WHERE key = $1`, key)
	return err
}

// --- Settings (app_settings 'notify_settings') ----------------------------------------------------

// SettingsKey is the app_settings key of the notification settings.
const SettingsKey = "notify_settings"

// ShipSelection is Settings.shipAlertShips: "all", "mine" or a list of ship ids.
type ShipSelection struct {
	Mode string   // "all" | "mine" | "list"
	IDs  []string // Mode "list" only
}

func (s ShipSelection) MarshalJSON() ([]byte, error) {
	if s.Mode == "list" {
		ids := s.IDs
		if ids == nil {
			ids = []string{}
		}
		return json.Marshal(ids)
	}
	return json.Marshal(s.Mode)
}

func (s *ShipSelection) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = ShipSelection{Mode: str}
		return nil
	}
	var ids []string
	if err := json.Unmarshal(b, &ids); err != nil {
		return err
	}
	if ids == nil {
		ids = []string{}
	}
	*s = ShipSelection{Mode: "list", IDs: ids}
	return nil
}

// Includes reports whether a list selection names the ship (filter.ships.includes(clientId)).
func (s ShipSelection) Includes(id string) bool {
	for _, x := range s.IDs {
		if x == id {
			return true
		}
	}
	return false
}

// Settings is notifications.ts Settings. Extra keeps any other keys found in the stored value, so a
// load/save round trip keeps them (as the TS object spread does).
type Settings struct {
	// Notify about official alerts covering tracked cities.
	CapCities bool `json:"capCities"`
	// Least severe CAP level to announce for cities: Extreme | Severe | Moderate | Minor.
	CapMinSeverity string `json:"capMinSeverity"`
	// Least severe ship-sent alert level to announce: CRITICAL | WARNING | INFO | off.
	ShipAlertMinLevel string `json:"shipAlertMinLevel"`
	// Which ships' alerts notify.
	ShipAlertShips ShipSelection `json:"shipAlertShips"`
	// Alert types (alertKey) that never notify.
	ShipAlertMutedKeys []string `json:"shipAlertMutedKeys"`

	Extra map[string]json.RawMessage `json:"-"`
}

// DefaultSettings is DEFAULT_SETTINGS.
func DefaultSettings() Settings {
	return Settings{
		CapCities:          true,
		CapMinSeverity:     "Severe",
		ShipAlertMinLevel:  "WARNING",
		ShipAlertShips:     ShipSelection{Mode: "all"},
		ShipAlertMutedKeys: []string{},
	}
}

var knownSettingKeys = []string{"capCities", "capMinSeverity", "shipAlertMinLevel", "shipAlertShips", "shipAlertMutedKeys"}

// MarshalJSON writes the known keys in DEFAULT_SETTINGS order, then the extra keys.
func (s Settings) MarshalJSON() ([]byte, error) {
	muted := s.ShipAlertMutedKeys
	if muted == nil {
		muted = []string{}
	}
	vals := []any{s.CapCities, s.CapMinSeverity, s.ShipAlertMinLevel, s.ShipAlertShips, muted}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range knownSettingKeys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		vb, err := json.Marshal(vals[i])
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	extra := make([]string, 0, len(s.Extra))
	for k := range s.Extra {
		extra = append(extra, k)
	}
	sort.Strings(extra)
	for _, k := range extra {
		kb, _ := json.Marshal(k)
		buf.WriteByte(',')
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(s.Extra[k])
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// mergeSettings applies a stored value over the defaults ({...DEFAULT_SETTINGS, ...stored}). A known
// key whose stored value has the wrong type keeps its default.
func mergeSettings(raw []byte) Settings {
	s := DefaultSettings()
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return s
	}
	for k, v := range m {
		switch k {
		case "capCities":
			_ = json.Unmarshal(v, &s.CapCities)
		case "capMinSeverity":
			_ = json.Unmarshal(v, &s.CapMinSeverity)
		case "shipAlertMinLevel":
			_ = json.Unmarshal(v, &s.ShipAlertMinLevel)
		case "shipAlertShips":
			var sel ShipSelection
			if json.Unmarshal(v, &sel) == nil {
				s.ShipAlertShips = sel
			}
		case "shipAlertMutedKeys":
			var keys []string
			if json.Unmarshal(v, &keys) == nil && keys != nil {
				s.ShipAlertMutedKeys = keys
			}
		default:
			if s.Extra == nil {
				s.Extra = map[string]json.RawMessage{}
			}
			s.Extra[k] = v
		}
	}
	return s
}

// LoadSettings reads notify_settings over the defaults.
func LoadSettings(ctx context.Context, db DB) (Settings, error) {
	rows, err := db.Query(ctx, `SELECT value FROM app_settings WHERE key = $1`, SettingsKey)
	if err != nil {
		return Settings{}, err
	}
	raw, err := pgx.CollectOneRow(rows, pgx.RowTo[[]byte])
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultSettings(), nil
	}
	if err != nil {
		return Settings{}, err
	}
	return mergeSettings(raw), nil
}

// SaveSettings stores the settings (upsert into app_settings).
func SaveSettings(ctx context.Context, db DB, s Settings) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx,
		`INSERT INTO app_settings (key, value) VALUES ($1, $2::jsonb)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		SettingsKey, string(b))
	return err
}

// ShipAlertFilter is what shipAlertSettings() returns: which ship alerts notify.
type ShipAlertFilter struct {
	MinLevel  string        `json:"minLevel"` // CRITICAL | WARNING | INFO | off
	Ships     ShipSelection `json:"ships"`
	MutedKeys []string      `json:"mutedKeys"`
}

// ShipAlertSettings is notifications.ts shipAlertSettings (for the ship-alert sync).
func ShipAlertSettings(ctx context.Context, db DB) (ShipAlertFilter, error) {
	s, err := LoadSettings(ctx, db)
	if err != nil {
		return ShipAlertFilter{}, err
	}
	return ShipAlertFilter{MinLevel: s.ShipAlertMinLevel, Ships: s.ShipAlertShips, MutedKeys: s.ShipAlertMutedKeys}, nil
}
