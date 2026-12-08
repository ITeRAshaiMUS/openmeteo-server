package ramus

// JavaScript value semantics for decoded JSON (Number(x), String(x)), so the port treats RAMUS
// replies exactly as the TS code did.

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

func isFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// jsNumber is Number(v) for a decoded JSON value; present=false is undefined (NaN).
func jsNumber(v any, present bool) float64 {
	if !present {
		return math.NaN()
	}
	switch x := v.(type) {
	case nil:
		return 0
	case float64:
		return x
	case int:
		return float64(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		return jsNumberFromString(x)
	case []any:
		switch len(x) {
		case 0:
			return 0
		case 1:
			if x[0] == nil {
				return 0
			}
			return jsNumberFromString(jsString(x[0]))
		}
		return math.NaN()
	default:
		return math.NaN()
	}
}

// jsNumberFromString is Number(string): whitespace-only → 0, decimal / exponent / 0x 0o 0b / Infinity.
func jsNumberFromString(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			if n, err := strconv.ParseUint(s[2:], base, 64); err == nil {
				return float64(n)
			}
			return math.NaN()
		}
	}
	lower := strings.ToLower(s)
	if strings.ContainsAny(s, "_xXpP") || strings.Contains(lower, "inf") || strings.Contains(lower, "nan") {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		var ne *strconv.NumError
		if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
			return f
		}
		return math.NaN()
	}
	return f
}

// jsNumberString is String(number).
func jsNumberString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	a := math.Abs(f)
	if a >= 1e21 || a < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		return mant + "e" + string(sign) + exp
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// jsString is String(v) for a decoded JSON value.
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case float64:
		return jsNumberString(x)
	case int:
		return strconv.Itoa(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if e != nil {
				parts[i] = jsString(e)
			}
		}
		return strings.Join(parts, ",")
	default:
		return "[object Object]"
	}
}

// jsStringOf is String(obj[key]) ("undefined" when the key is missing).
func jsStringOf(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return "undefined"
	}
	return jsString(v)
}

// textParam is how node-pg sends a JS value into a text column: null/undefined → NULL,
// numbers/booleans as their string form, objects as JSON.
func textParam(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return x
	case float64, bool, int:
		return jsString(x)
	default:
		return jsonParam(x)
	}
}

// intParam sends a JS value into an integer column (null stays NULL).
func intParam(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
		return x
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	default:
		return textParam(x)
	}
}

// jsonParam is json(): null → NULL, else JSON.stringify(v) (a string, sent to jsonb as-is).
func jsonParam(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return string(b)
}

// timeParam is ts(): falsy → NULL, else new Date(v). An invalid date is an error (node-pg would
// send an invalid timestamp and the INSERT would fail).
func timeParam(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		if x == "" {
			return nil, nil
		}
		if t, ok := parseDate(x); ok {
			return t, nil
		}
	case float64:
		if x == 0 || math.IsNaN(x) {
			return nil, nil
		}
		if isFinite(x) && math.Abs(x) <= 8.64e15 {
			return time.UnixMilli(int64(x)).UTC(), nil
		}
	case bool:
		if !x {
			return nil, nil
		}
		return time.UnixMilli(1).UTC(), nil
	}
	return nil, errors.New("invalid input syntax for type timestamp with time zone: \"Invalid Date\"")
}

// parseDate accepts the date strings `new Date(x)` accepts in practice: ISO 8601 / RFC 3339
// (with or without zone, seconds or fractions) and plain dates (UTC).
func parseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z0700",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04",
		time.RFC1123,
		time.RFC1123Z,
	}
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t, true
		}
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// sliceUTF16 is s.slice(0, n) on a JS string (n UTF-16 code units).
func sliceUTF16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}
