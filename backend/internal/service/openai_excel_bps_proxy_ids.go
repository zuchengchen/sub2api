package service

import (
	"encoding/json"
	"math"
)

const (
	ExcelBPSProxyModeKey     = "openai_excel_bps_proxy_mode"
	ExcelBPSProxyIDsKey      = "openai_excel_bps_proxy_ids"
	ExcelBPSProxyModeSession = "session"
	ExcelBPSProxyModeRequest = "request"
)

func parseExcelBPSProxyIDs(raw any) ([]int64, bool) {
	var values []any
	switch v := raw.(type) {
	case nil:
		return nil, true
	case []int64:
		for _, id := range v {
			values = append(values, id)
		}
	case []int:
		for _, id := range v {
			values = append(values, id)
		}
	case []any:
		values = v
	default:
		return nil, false
	}
	ids := make([]int64, 0, len(values))
	seen := make(map[int64]bool, len(values))
	for _, rawID := range values {
		var id int64
		switch value := rawID.(type) {
		case int:
			id = int64(value)
		case int64:
			id = value
		case float64:
			if math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) || value > 9007199254740991 {
				return nil, false
			}
			id = int64(value)
		case json.Number:
			var err error
			id, err = value.Int64()
			if err != nil {
				return nil, false
			}
		default:
			return nil, false
		}
		if id <= 0 {
			return nil, false
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, true
}
