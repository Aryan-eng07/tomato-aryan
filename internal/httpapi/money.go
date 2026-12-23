package httpapi

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// PaiseToRupees converts integer paise to a JSON-friendly float with at most 2 decimals.
func PaiseToRupees(paise int64) float64 {
	return math.Round(float64(paise)) / 100.0
}

// ParseRupeesToPaise parses a decimal rupee string (e.g. "240", "159.50", "10.5")
// into exact integer paise, rejecting more than 2 fractional digits or non-positive values.
func ParseRupeesToPaise(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty amount")
	}
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("amount must be positive")
	}
	s = strings.TrimPrefix(s, "+")

	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("invalid decimal amount %q", s)
	}
	wholeStr := parts[0]
	if wholeStr == "" {
		wholeStr = "0"
	}
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil || whole < 0 {
		return 0, fmt.Errorf("invalid whole amount %q", s)
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 0 {
			return 0, fmt.Errorf("invalid decimal amount %q", s)
		}
		if len(f) > 2 {
			// Allow trailing zeros like "240.000".
			trimmed := strings.TrimRight(f[2:], "0")
			if trimmed != "" {
				return 0, fmt.Errorf("amount %q has more than 2 decimal places", s)
			}
			f = f[:2]
		}
		if len(f) == 1 {
			f += "0"
		}
		frac, err = strconv.ParseInt(f, 10, 64)
		if err != nil || frac < 0 {
			return 0, fmt.Errorf("invalid fractional amount %q", s)
		}
	}
	total := whole*100 + frac
	if total <= 0 {
		return 0, fmt.Errorf("amount must be greater than zero")
	}
	return total, nil
}
