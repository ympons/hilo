package hiera

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/ympons/hilo/internal/yamlx"
)

// ToString formats a scalar the way the data model inserts it into text.
// Maps and lists have no string form and return an error.
func ToString(v any) (string, error) {
	switch t := v.(type) {
	case nil:
		return "", nil
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	case int:
		return strconv.Itoa(t), nil
	case int64:
		return strconv.FormatInt(t, 10), nil
	case uint64:
		return strconv.FormatUint(t, 10), nil
	case float64:
		return FormatFloat(t), nil
	case map[string]any, *yamlx.Map:
		return "", fmt.Errorf("a map cannot be used as text")
	case []any:
		return "", fmt.Errorf("a list cannot be used as text")
	}
	return "", fmt.Errorf("unsupported value of type %T", v)
}

// FormatFloat renders a float with the shortest round-tripping digits,
// always keeping a decimal point, and switching to exponent form outside
// 1e-4 <= |f| < 1e16.
func FormatFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case math.IsNaN(f):
		return "NaN"
	case f == 0:
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expStr, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expStr)
	digits := strings.Replace(mant, ".", "", 1)
	decpt := exp + 1
	switch {
	case decpt > 0 && decpt <= 16:
		if decpt >= len(digits) {
			return sign + digits + strings.Repeat("0", decpt-len(digits)) + ".0"
		}
		return sign + digits[:decpt] + "." + digits[decpt:]
	case decpt <= 0 && decpt > -4:
		return sign + "0." + strings.Repeat("0", -decpt) + digits
	}
	rest := digits[1:]
	if rest == "" {
		rest = "0"
	}
	return fmt.Sprintf("%s%s.%se%+03d", sign, digits[:1], rest, decpt-1)
}
