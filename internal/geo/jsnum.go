package geo

import (
	"math"
	"strconv"
	"strings"
)

// ToFixed is +x.toFixed(digits) in JavaScript: x rounded to `digits` decimals, halves (of the exact
// binary value) rounded away from zero, returned as a number. digits must be 0..100.
func ToFixed(x float64, digits int) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) >= 1e21 {
		return x
	}
	s := ToFixedString(x, digits)
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// ToFixedString is x.toFixed(digits) in JavaScript (for finite |x| < 1e21).
func ToFixedString(x float64, digits int) string {
	if math.IsNaN(x) {
		return "NaN"
	}
	if math.IsInf(x, 0) || math.Abs(x) >= 1e21 {
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	neg := x < 0
	// The exact decimal expansion of a double has at most 1074 fractional digits.
	exact := strconv.FormatFloat(math.Abs(x), 'f', 1080, 64)
	intPart, frac, _ := strings.Cut(exact, ".")
	digitsStr := []byte(intPart + frac[:digits])
	if frac[digits] >= '5' {
		i := len(digitsStr) - 1
		for ; i >= 0; i-- {
			if digitsStr[i] == '9' {
				digitsStr[i] = '0'
				continue
			}
			digitsStr[i]++
			break
		}
		if i < 0 {
			digitsStr = append([]byte{'1'}, digitsStr...)
		}
	}
	n := len(digitsStr) - digits
	out := string(digitsStr[:n])
	if digits > 0 {
		out += "." + string(digitsStr[n:])
	}
	if neg { // x < 0 is false for -0, as in JS
		out = "-" + out
	}
	return out
}
