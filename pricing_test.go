package main

// pricing_test.go —— 每请求费用估算的回归测试。
//
// 重点不在「算术对不对」这一层，而是几条**容易写错且后果严重**的语义：
//   1. 匹配优先级：精确 > 最长前缀 > `*` 兜底（宽规则不能静默覆盖窄规则）
//   2. 匹配不到 / 单价为零 → **不返回金额**（而不是返回 0，0 会被读成免费）
//   3. 缓存命中价缺省时按全价计（保守，不低估成本）
//   4. 脏 usage（缓存数 > 输入数）不会算出负金额
//   5. BOM / 损坏 / 非法价格表的降级路径
//   6. 会话汇总：不同币种不混加

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPricingMatchPrecedence(t *testing.T) {
	tbl := PricingTable{Rules: []PriceRule{
		{Match: "*", InputPerMTok: 9, OutputPerMTok: 9, Currency: "USD"},
		{Match: "deepseek-*", InputPerMTok: 1, OutputPerMTok: 2, Currency: "USD"},
		{Match: "deepseek-reasoner-*", InputPerMTok: 3, OutputPerMTok: 4, Currency: "USD"},
		{Match: "deepseek-reasoner", InputPerMTok: 5, OutputPerMTok: 6, Currency: "USD"},
	}}

	cases := []struct {
		model string
		want  float64
	}{
		{"deepseek-reasoner", 5},         // 精确胜出
		{"deepseek-reasoner-v2", 3},      // 最长前缀胜出
		{"deepseek-chat", 1},             // 中等前缀
		{"gpt-4o", 9},                    // 仅兜底
	}
	for _, c := range cases {
		r, ok := tbl.matchRule(c.model)
		if !ok {
			t.Fatalf("%s 应命中规则", c.model)
		}
		if r.InputPerMTok != c.want {
			t.Fatalf("%s 命中 inputPerMTok=%v，期望 %v", c.model, r.InputPerMTok, c.want)
		}
	}
}

func TestPricingUnknownModelNoAmount(t *testing.T) {
	tbl := PricingTable{Rules: []PriceRule{{Match: "deepseek-chat", InputPerMTok: 1, OutputPerMTok: 2}}}
	u := &usageInfo{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}
	if _, _, ok := tbl.EstimateCost("some-unknown-model", u); ok {
		t.Fatal("未匹配到价格的模型不应返回金额（否则会被误读为免费/有价）")
	}
}

func TestPricingZeroPriceNoAmount(t *testing.T) {
	// 示例表里的 `aggregate/*` 是「未填单价」占位，必须视为无价格。
	tbl := PricingTable{Rules: []PriceRule{{Match: "aggregate/*", InputPerMTok: 0, OutputPerMTok: 0}}}
	u := &usageInfo{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}
	if _, _, ok := tbl.EstimateCost("aggregate/deepseek-v4-pro", u); ok {
		t.Fatal("单价为 0 的规则视为未配置，不应返回金额")
	}
}

func TestPricingZeroUsageNoAmount(t *testing.T) {
	tbl := PricingTable{Rules: []PriceRule{{Match: "m", InputPerMTok: 1, OutputPerMTok: 2}}}
	if _, _, ok := tbl.EstimateCost("m", &usageInfo{}); ok {
		t.Fatal("全零占位 usage 不应产生金额")
	}
	if _, _, ok := tbl.EstimateCost("m", nil); ok {
		t.Fatal("nil usage 不应产生金额")
	}
}

func TestPricingCostMath(t *testing.T) {
	// 输入 1 美元/百万，输出 2 美元/百万，缓存价 0.25。
	tbl := PricingTable{Rules: []PriceRule{
		{Match: "m", InputPerMTok: 1, OutputPerMTok: 2, CachedInputPerMTok: 0.25, Currency: "USD"},
	}}
	u := &usageInfo{PromptTokens: 1_000_000, CompletionTokens: 500_000, TotalTokens: 1_500_000, CachedTokens: 400_000}
	cost, cur, ok := tbl.EstimateCost("m", u)
	if !ok {
		t.Fatal("应算出金额")
	}
	// 未命中 600k * 1 + 命中 400k * 0.25 + 输出 500k * 2 = 0.6 + 0.1 + 1.0 = 1.7
	want := 1.7
	if diff := cost - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("cost=%v，期望 %v", cost, want)
	}
	if cur != "USD" {
		t.Fatalf("currency=%q", cur)
	}
}

func TestPricingCachedFallsBackToFullPrice(t *testing.T) {
	// 未配置缓存价时按全价计——保守（可能高估），绝不低估。
	tbl := PricingTable{Rules: []PriceRule{
		{Match: "m", InputPerMTok: 1, OutputPerMTok: 0, Currency: "USD"},
	}}
	u := &usageInfo{PromptTokens: 1_000_000, TotalTokens: 1_000_000, CachedTokens: 1_000_000}
	cost, _, ok := tbl.EstimateCost("m", u)
	if !ok {
		t.Fatal("应算出金额")
	}
	if diff := cost - 1.0; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("缓存价缺省应按全价计 cost=1，得到 %v", cost)
	}
}

func TestPricingDirtyCachedTokensClamped(t *testing.T) {
	// 缓存数 > 输入数（脏数据）不能算出负金额。
	tbl := PricingTable{Rules: []PriceRule{
		{Match: "m", InputPerMTok: 1, OutputPerMTok: 0, CachedInputPerMTok: 0.5, Currency: "USD"},
	}}
	u := &usageInfo{PromptTokens: 100, TotalTokens: 100, CachedTokens: 999}
	cost, _, ok := tbl.EstimateCost("m", u)
	if !ok {
		t.Fatal("应算出金额")
	}
	if cost < 0 {
		t.Fatalf("脏数据不得产生负金额，得到 %v", cost)
	}
	// 全部按命中计：100 * 0.5 / 1e6
	if diff := cost - 0.00005; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("cost=%v，期望 0.00005", cost)
	}
}

func TestValidatePricingDropsBadRules(t *testing.T) {
	tbl, err := validatePricing(PricingTable{Rules: []PriceRule{
		{Match: "  ", InputPerMTok: 1, OutputPerMTok: 1},        // 空 match → 丢
		{Match: "neg", InputPerMTok: -1, OutputPerMTok: 1},      // 负价 → 丢
		{Match: "ok", InputPerMTok: 1, OutputPerMTok: 2},        // 保留
		{Match: "ok", InputPerMTok: 3, OutputPerMTok: 4},        // 后者覆盖
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(tbl.Rules) != 1 {
		t.Fatalf("应只剩 1 条，得到 %d: %+v", len(tbl.Rules), tbl.Rules)
	}
	if tbl.Rules[0].InputPerMTok != 3 {
		t.Fatalf("同 match 应后者覆盖，得到 %v", tbl.Rules[0].InputPerMTok)
	}
}

func TestValidatePricingEmptyIsError(t *testing.T) {
	if _, err := validatePricing(PricingTable{}); err == nil {
		t.Fatal("空表应报错，以便回退默认示例表")
	}
}

func TestPricingLoadWritesDefaultThenToleratesBOM(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(homeEnv, dir)
	appSub := filepath.Join(dir, "deepseek-desktop")
	if err := os.MkdirAll(appSub, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1) 文件不存在 → 写出示例表并返回它。
	tbl := LoadPricingTable()
	if len(tbl.Rules) == 0 {
		t.Fatal("首次加载应写出并返回示例价格表")
	}
	path := filepath.Join(appSub, "pricing.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("示例 pricing.json 未写出: %v", err)
	}

	// 2) 用户改成带 BOM 的自定义表 → 必须生效（不能静默忽略）。
	custom := PricingTable{Rules: []PriceRule{
		{Match: "my-model", InputPerMTok: 7, OutputPerMTok: 8, Currency: "CNY"},
	}}
	body, err := json.Marshal(custom)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(append([]byte{}, utf8BOM...), body...), 0o600); err != nil {
		t.Fatal(err)
	}
	got := LoadPricingTable()
	if len(got.Rules) != 1 || got.Rules[0].Match != "my-model" {
		t.Fatalf("带 BOM 的自定义价格表未生效: %+v", got.Rules)
	}
	if st := (&ChatService{}).PricingInfo(); st.LoadErr != "" {
		t.Fatalf("带 BOM 的合法价格表不应报错，得到 %q", st.LoadErr)
	}
}

func TestPricingLoadCorruptFallsBackWithReason(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(homeEnv, dir)
	appSub := filepath.Join(dir, "deepseek-desktop")
	if err := os.MkdirAll(appSub, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(appSub, "pricing.json")
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	tbl := LoadPricingTable()
	if len(tbl.Rules) == 0 {
		t.Fatal("损坏时应退回默认示例表，保证功能可用")
	}
	st := (&ChatService{}).PricingInfo()
	if st.LoadErr == "" {
		t.Fatal("损坏的价格表必须留下可读原因，不能静默忽略")
	}
	if !strings.Contains(st.LoadErr, "pricing.json") {
		t.Fatalf("错误信息应指明 pricing.json，得到 %q", st.LoadErr)
	}
}

func TestFormatCost(t *testing.T) {
	cases := []struct{ amount float64; cur, want string }{
		{0, "USD", ""},                        // 0 → 空（不显示）
		{0.0000004, "USD", "$4.00e-07"},       // 极小值用科学计数
		{0.000123, "USD", "$0.000123"},        // 单请求常见量级
		{0.5, "CNY", "¥0.5000"},               // 中等量级
		{12.5, "USD", "$12.50"},               // 大额
		{0.001, "EUR", "EUR 0.001000"},        // 未知币种显示代码
	}
	for _, c := range cases {
		if got := FormatCost(c.amount, c.cur); got != c.want {
			t.Fatalf("FormatCost(%v,%s)=%q，期望 %q", c.amount, c.cur, got, c.want)
		}
	}
}

func TestAnnotateUsageCostUnknownModelLeavesZero(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(homeEnv, dir)
	// 只留一条与目标无关的规则，确保「匹配不到」路径。
	appSub := filepath.Join(dir, "deepseek-desktop")
	if err := os.MkdirAll(appSub, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"rules":[{"match":"only-this","inputPerMTok":1,"outputPerMTok":1}]}`
	if err := os.WriteFile(filepath.Join(appSub, "pricing.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	LoadPricingTable()

	u := &usageInfo{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}
	annotateUsageCost("unknown/model", u)
	if u.Cost != 0 || u.Currency != "" {
		t.Fatalf("匹配不到价格时不得写金额，得到 cost=%v cur=%q", u.Cost, u.Currency)
	}
	// 序列化后不应出现 cost 字段（UI 才不会被误导）
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\"cost\"") {
		t.Fatalf("无价格时 usage_json 不应含 cost 字段: %s", raw)
	}

	// 命中规则后应写入金额。
	if err := os.WriteFile(filepath.Join(appSub, "pricing.json"),
		[]byte(`{"rules":[{"match":"unknown/*","inputPerMTok":1,"outputPerMTok":2,"currency":"USD"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	LoadPricingTable()
	u2 := &usageInfo{PromptTokens: 1_000_000, CompletionTokens: 0, TotalTokens: 1_000_000}
	annotateUsageCost("unknown/model", u2)
	if u2.Cost <= 0 || u2.Currency != "USD" {
		t.Fatalf("命中规则后应写入金额，得到 cost=%v cur=%q", u2.Cost, u2.Currency)
	}
}

func TestSessionUsageSummaryCostMixedCurrency(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}

	// USD 两条 + CNY 一条：CNY 不应被混加进 USD 合计。
	for _, u := range []*usageInfo{
		{PromptTokens: 100, TotalTokens: 100, Cost: 0.001, Currency: "USD"},
		{PromptTokens: 100, TotalTokens: 100, Cost: 0.002, Currency: "USD"},
		{PromptTokens: 100, TotalTokens: 100, Cost: 5, Currency: "CNY"},
	} {
		if err := store.AppendMessageWithUsage(id, "assistant", "x", "", u, false); err != nil {
			t.Fatal(err)
		}
	}

	sum, err := store.GetSessionUsageSummary(id)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Currency != "USD" {
		t.Fatalf("币种应以首条带价格条目为准，得到 %q", sum.Currency)
	}
	if diff := sum.Cost - 0.003; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("USD 合计应为 0.003（不含 CNY），得到 %v", sum.Cost)
	}
	if sum.PricedMessages != 2 {
		t.Fatalf("PricedMessages 应为 2，得到 %d", sum.PricedMessages)
	}
}