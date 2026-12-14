package openai

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// UsageValid checks a provider usage or hosted image usage object before
// converting JSON numbers to token counts. It validates reported counters,
// not completeness: an omitted field does not imply a reported zero.
func UsageValid(value gjson.Result) bool {
	return value.IsObject() && gjson.Valid(value.Raw) && usageCountersValid(value, 0)
}

func usageCountersValid(value gjson.Result, depth int) bool {
	seen := make(map[string]struct{})
	valid := true
	value.ForEach(func(key, v gjson.Result) bool {
		if _, duplicate := seen[key.Str]; duplicate {
			valid = false
			return false
		}
		seen[key.Str] = struct{}{}
		switch {
		case strings.HasSuffix(key.Str, "tokens"):
			// gjson.Int would otherwise coerce strings, booleans and fractions.
			_, err := strconv.ParseUint(v.Raw, 10, strconv.IntSize-1)
			valid = v.Type == gjson.Number && err == nil
		case v.IsObject() && depth < 2:
			// Includes cache_write_tokens_details nested under input_tokens_details.
			valid = usageCountersValid(v, depth+1)
		}
		return valid
	})
	return valid
}
