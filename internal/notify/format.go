package notify

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // IANA zones for city rule times, even without system tzdata

	"openmeteo-server/internal/geo"
)

// jsNum is String(number) in JavaScript.
func jsNum(f float64) string {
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

// round1 is Math.round(v * 10) / 10.
func round1(v float64) float64 { return geo.JSRound(v*10) / 10 }

// fmtValue is notifications.ts fmtValue: metres with 2 decimals, anything else to 0.1, then the unit.
func fmtValue(v float64, unit string) string {
	var s string
	if unit == "m" {
		s = geo.ToFixedString(v, 2)
	} else {
		s = jsNum(round1(v))
	}
	if unit != "" {
		s += " " + unit
	}
	return s
}

// opSign is ≥ for ">=", ≤ otherwise.
func opSign(op string) string {
	if op == ">=" {
		return "≥"
	}
	return "≤"
}

// loadZone resolves an IANA time zone the way Intl.DateTimeFormat does for the names
// Open-Meteo returns; an unknown zone is a RangeError in JS, an error here.
func loadZone(tz string) (*time.Location, error) {
	if tz == "" {
		return nil, fmt.Errorf("Invalid time zone specified: %s", tz)
	}
	if strings.EqualFold(tz, "UTC") {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("Invalid time zone specified: %s", tz)
	}
	return loc, nil
}

// WeekdayTime is d.toLocaleString("en-GB", {weekday: "short", hour: "2-digit", minute: "2-digit",
// timeZone}), e.g. "Tue 14:05".
func WeekdayTime(d time.Time, loc *time.Location) string {
	return d.In(loc).Format("Mon 15:04")
}
