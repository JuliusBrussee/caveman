package trim2

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	extremeFieldRe     = regexp.MustCompile(`(^|[,{[:space:]])"?([A-Za-z_][A-Za-z0-9_.-]*)"?[[:space:]]*[:=][[:space:]]*("[^"\\]*(\\.[^"\\]*)*"|'[^']*'|[^,[:space:]}]+)`)
	extremeQueryWordRe = regexp.MustCompile(`[a-z0-9]+`)
)

type numericField struct {
	value float64
	valid bool
}

type extremeDirection struct {
	maximum bool
	minimum bool
}

// numericExtremeLinePins finds rows that could answer an explicit numerical
// extrema query. Unknown or malformed records are mandatory too: dropping one
// would turn an unparseable value into an unverified maximum or minimum.
func numericExtremeLinePins(lines []string, query string) ([]bool, bool) {
	direction, extreme := classifyExtremeQuery(query)
	if !extreme {
		return nil, false
	}

	fieldsByLine := make([]map[string]numericField, len(lines))
	allKeys := make(map[string]bool)
	for i, line := range lines {
		fields := numericFieldsInLine(line)
		fieldsByLine[i] = fields
		for key := range fields {
			allKeys[key] = true
		}
	}

	words := extremeQueryWords(query)
	var targetKeys []string
	for key := range allKeys {
		if mentionsExtremeField(words, key) && hasValidNumericValue(fieldsByLine, key) {
			targetKeys = append(targetKeys, key)
		}
	}
	if len(targetKeys) == 0 {
		for key := range allKeys {
			if isTimingMetricKey(key) {
				targetKeys = append(targetKeys, key)
			}
		}
	}
	if len(targetKeys) == 0 && !queryHasTimingExtreme(words) {
		for key := range allKeys {
			if isNumericMetricKey(key) {
				targetKeys = append(targetKeys, key)
			}
		}
	}
	if len(targetKeys) == 0 {
		return nil, true
	}
	// Map iteration order must not affect tie handling or tests.
	for i := 1; i < len(targetKeys); i++ {
		for j := i; j > 0 && targetKeys[j] < targetKeys[j-1]; j-- {
			targetKeys[j], targetKeys[j-1] = targetKeys[j-1], targetKeys[j]
		}
	}

	minimums := make(map[string]float64, len(targetKeys))
	maximums := make(map[string]float64, len(targetKeys))
	validCounts := make(map[string]int, len(targetKeys))
	pins := make([]bool, len(lines))
	for i, raw := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		fields := fieldsByLine[i]
		if len(fields) == 0 && !strings.HasPrefix(line, "{") {
			// A non-record line might itself contain the answer. Keep it when the
			// selector cannot classify it as part of the numeric data set.
			pins[i] = true
			continue
		}
		for _, key := range targetKeys {
			field, ok := fields[key]
			if !ok || !field.valid {
				pins[i] = true
				continue
			}
			if validCounts[key] == 0 || field.value < minimums[key] {
				minimums[key] = field.value
			}
			if validCounts[key] == 0 || field.value > maximums[key] {
				maximums[key] = field.value
			}
			validCounts[key]++
		}
	}
	for _, key := range targetKeys {
		if validCounts[key] == 0 {
			return pins, true
		}
	}
	for i, fields := range fieldsByLine {
		for _, key := range targetKeys {
			field, ok := fields[key]
			if !ok || !field.valid {
				continue
			}
			if direction.maximum && field.value == maximums[key] || direction.minimum && field.value == minimums[key] {
				pins[i] = true
			}
		}
	}
	return pins, true
}

func classifyExtremeQuery(query string) (extremeDirection, bool) {
	words := extremeQueryWords(query)
	var direction extremeDirection
	for _, word := range words {
		switch word {
		case "max", "maximum", "maximal", "highest", "largest", "greatest", "slowest", "longest", "peak", "top":
			direction.maximum = true
		case "min", "minimum", "minimal", "lowest", "smallest", "least", "fastest", "shortest", "cheapest", "bottom":
			direction.minimum = true
		}
	}
	return direction, direction.maximum || direction.minimum
}

func extremeQueryWords(query string) []string {
	return extremeQueryWordRe.FindAllString(strings.ToLower(query), -1)
}

func hasValidNumericValue(fieldsByLine []map[string]numericField, key string) bool {
	for _, fields := range fieldsByLine {
		if field, ok := fields[key]; ok && field.valid {
			return true
		}
	}
	return false
}

func queryHasTimingExtreme(words []string) bool {
	for _, word := range words {
		switch word {
		case "slowest", "fastest", "longest", "shortest":
			return true
		}
	}
	return false
}

func mentionsExtremeField(words []string, key string) bool {
	normalizedKey := normalizeExtremeKey(key)
	if normalizedKey == "" {
		return false
	}
	var joined strings.Builder
	for _, word := range words {
		if word == normalizedKey {
			return true
		}
		joined.WriteString(word)
	}
	return len(normalizedKey) >= 4 && strings.Contains(joined.String(), normalizedKey)
}

func normalizeExtremeKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isTimingMetricKey(key string) bool {
	normalized := normalizeExtremeKey(key)
	return normalized == "ms" || strings.HasSuffix(normalized, "ms") || normalized == "msec" ||
		strings.HasSuffix(normalized, "msec") || normalized == "rtt" ||
		normalized == "time" || strings.HasSuffix(normalized, "time") ||
		strings.Contains(normalized, "latency") || strings.Contains(normalized, "duration") ||
		strings.Contains(normalized, "elapsed") || strings.Contains(normalized, "millisecond") ||
		normalized == "second" || normalized == "seconds" || strings.HasSuffix(normalized, "seconds")
}

func isNumericMetricKey(key string) bool {
	if isTimingMetricKey(key) {
		return true
	}
	normalized := normalizeExtremeKey(key)
	for _, suffix := range []string{
		"byte", "bytes", "size", "count", "token", "tokens", "score", "value", "amount",
		"price", "cost", "total", "rate", "ratio", "percent", "percentage", "retry",
		"retries", "attempt", "attempts", "requests", "errors", "failures", "memory", "cpu",
	} {
		if normalized == suffix || strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

func numericFieldsInLine(line string) map[string]numericField {
	fields := make(map[string]numericField)
	for _, match := range extremeFieldRe.FindAllStringSubmatch(line, -1) {
		if len(match) < 4 {
			continue
		}
		key := strings.ToLower(match[2])
		raw := strings.TrimSpace(strings.Trim(match[3], `"'`))
		value, err := strconv.ParseFloat(raw, 64)
		fields[key] = numericField{value: value, valid: err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)}
	}
	return fields
}
