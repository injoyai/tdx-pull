package acceptance_test

import (
	"testing"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/protocol"
)

// 通过 -overlay 将 _fixtures/zzq.go 挂载到 SDK 的 protocol/market/zzq.go。
func TestZZQStandardMarket(t *testing.T) {
	if _, ok := protocol.MarketID("zzq").Exchange(); !ok {
		t.Skip("zzq fixture 未挂载，跳过验收用例")
	}
	row := &model.CodeModel{Exchange: "zzq", Code: "123456"}
	if code := row.FullCode(); code != "zzq.123456" {
		t.Fatalf("元数据查询代码=%q", code)
	}
	if err := model.ValidateCodes(model.CodeModels{row}); err != nil {
		t.Fatal(err)
	}
}
