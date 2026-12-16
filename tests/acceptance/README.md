# 行情同步验收

在 `tdx-pull` 根目录运行 `go test -v ./tests/acceptance`，可离线验证标准市场路由、服务内分钟处理和香港基金分钟线落库。未挂载测试市场时，ZZQ 用例会跳过。

## 挂载本地 SDK 测试市场

以下命令假设同级目录 `../tdx` 是与 [go.mod](../../go.mod) 匹配的 SDK 源码。按实际位置修改第一行。Go 不允许用 `-overlay` 替换模块缓存中的源码，因此用临时模块文件指向本地 SDK。原项目的依赖文件和 SDK 源码保持不变。

```sh
sdk=$(cd ../tdx && pwd)
mkdir -p output
tmp=$(mktemp -d "$PWD/output/accept.XXXXXX")
GOWORK=off go mod edit -print -replace="github.com/injoyai/tdx/v2=$sdk" > "$tmp/accept.mod"
cp go.sum "$tmp/accept.sum"
printf '{"Replace":{"%s/protocol/market/zzq.go":"%s/tests/acceptance/_fixtures/zzq.go"}}\n' \
  "$sdk" "$PWD" > "$tmp/zzq.json"
GOWORK=off go test -v -modfile="$tmp/accept.mod" -overlay="$tmp/zzq.json" \
  -run '^TestZZQ' . ./tests/acceptance
```

确认 `TestZZQAuctionWithoutTradeFallback` 和 `TestZZQStandardMarket` 都显示 `PASS`。前者检查只启用竞价拆分时的同步行为，后者检查自定义标准市场的元数据代码。

## 核对香港基金分钟倍率

在同一终端继续执行。此处只改临时副本中的香港基金分钟倍率，从 100 调为 10。固定报文的数量槽为 2，SQLite 回读的成交量应为 20。

```sh
sed 's/return hkEquityRules(SecurityFund), nil/rules := hkEquityRules(SecurityFund); rules.Minute.VolumeScale = 10; return rules, nil/' \
  "$sdk/protocol/market/hk.go" > "$tmp/_hk.go"
printf '{"Replace":{"%s/protocol/market/hk.go":"%s/_hk.go"}}\n' \
  "$sdk" "$tmp" > "$tmp/hk.json"
GOWORK=off TDX_ACCEPT_HK_FUND_MINUTE_SCALE=10 go test -v \
  -modfile="$tmp/accept.mod" -overlay="$tmp/hk.json" \
  -run '^TestHKFundMinuteRuleIsolation$' ./tests/acceptance
```
