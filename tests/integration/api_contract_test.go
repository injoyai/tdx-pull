package integration_test

import (
	"encoding/json"
	"testing"

	pull "github.com/injoyai/tdx-pull"
	"github.com/injoyai/tdx-pull/model"
)

func TestJSONUsesCurrentFieldNames(t *testing.T) {
	for _, tc := range []struct {
		value            any
		current, removed string
	}{
		{model.KlineDay{}, "Time", "TradingDate"},
		{model.KlineDay{}, "Time", "FloatStock"},
		{model.KlineDay{}, "Time", "TotalStock"},
		{model.KlineDay{}, "Time", "Turnover"},
		{model.KlineMinute{}, "Amount", "AmountUnknown"},
		{pull.Config{}, "Store", "Updated"},
		{pull.Config{}, "Store", "Tracker"},
		{pull.Config{}, "Store", "CodesStore"},
		{pull.Config{}, "Store", "GbbqStore"},
		{pull.Config{}, "Store", "WorkdayStore"},
	} {
		data, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields[tc.current]; !ok {
			t.Fatalf("%T is missing %s: %s", tc.value, tc.current, data)
		}
		if _, ok := fields[tc.removed]; ok {
			t.Fatalf("%T still exports %s", tc.value, tc.removed)
		}
	}
}
