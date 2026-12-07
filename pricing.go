package main

// pricing.go —— 每请求费用估算（P0-4 的补遗特性）。
//
// 设计取舍（务必和 README/ANALYSIS 的表述一致）：
//
//  1. **本地价格表，不联网**。价格随时会变，内置一份硬编码表必然过期，
//     因此价格来自应用数据目录下的 `pricing.json`（首次运行写出示例表），
//     用户可以自行增删改；改完调用 `ReloadPricing()` 或重启即生效。
//  2. **匹配不到的模型不显示金额**，绝不编造。这与 P5-5 自动更新「未配置就
//     如实说明关闭」是同一条原则：宁可缺省，也不给假数字。
//  3. 金额一律标注为**估算**：即使价格表正确，也只是「按 token 数 × 单价」
//     的线性折算，不包含缓存折扣的真实计费规则、阶梯价、最低消费等。
//  4. 缓存命中价（`cachedInputPerMTok`）可选：未提供时按普通输入价计，
//     即**偏保守（可能高估）**，而不是给出比实际更低的数字。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// PriceRule 一条价格规则。
//
// Match 支持三种形式（按优先级从高到低匹配）：
//   - 精确模型 ID：`deepseek-chat`
//   - 前缀通配：`deepseek-*`（匹配 `deepseek-reasoner` 等）
//   - 全通配：`*`（兜底）
//
// 单价单位统一为「每百万 token」，与各家 API 文档的报价方式一致。
type PriceRule struct {
	Match string `json:"match"`
	// InputPerMTok 输入（未命中缓存）单价 / 百万 token
	InputPerMTok float64 `json:"inputPerMTok"`
	// OutputPerMTok 输出单价 / 百万 token
	OutputPerMTok float64 `json:"outputPerMTok"`
	// CachedInputPerMTok 命中缓存的输入单价；缺省（0）按 InputPerMTok 计。
	CachedInputPerMTok float64 `json:"cachedInputPerMTok,omitempty"`
	// Currency 币种（CNY / USD）。缺省 USD。
	Currency string `json:"currency,omitempty"`
	// Note 备注（例如「示例价，请按官网校准」）
	Note string `json:"note,omitempty"`
}

// PricingTable 价格表。
type PricingTable struct {
	Rules []PriceRule `json:"rules"`
}

// DefaultPricing 首次运行写出的**示例**表。
//
// 注意：这里的数字仅作占位示范，用户必须按自己 provider 的官网报价校准。
// 之所以仍然给出具体值而不是留空，是因为留空会让功能开箱即「什么都不显示」，
// 用户难以判断是没配置好还是功能没生效——给出示例 + 明确 Note 更容易被发现和改正。
func DefaultPricing() PricingTable {
	return PricingTable{Rules: []PriceRule{
		{
			Match: "deepseek-chat", InputPerMTok: 0.27, OutputPerMTok: 1.10,
			CachedInputPerMTok: 0.07, Currency: "USD",
			Note: "示例价（DeepSeek V3 量级），请按官网校准",
		},
		{
			Match: "deepseek-reasoner", InputPerMTok: 0.55, OutputPerMTok: 2.19,
			CachedInputPerMTok: 0.14, Currency: "USD",
			Note: "示例价（DeepSeek R1 量级），请按官网校准",
		},
		{
			Match: "aggregate/*", InputPerMTok: 0, OutputPerMTok: 0, Currency: "USD",
			Note: "聚合网关按倍率计费，请填实际单价；单价为 0 时不计金额",
		},
	}}
}

// pricingPath 返回 pricing.json 路径（应用数据目录）。
func pricingPath() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "pricing.json"), nil
}

// 价格表进程级缓存：读盘只发生在启动 / ReloadPricing()，避免每条消息都读文件。
var pricingCache struct {
	mu    sync.RWMutex
	table PricingTable
	path  string
	err   string
}

// defaultCurrency 币种缺省值。
const defaultCurrency = "USD"

// normalizeCurrency 归一化币种：空 → USD；统一大写。
func normalizeCurrency(c string) string {
	c = strings.ToUpper(strings.TrimSpace(c))
	if c == "" {
		return defaultCurrency
	}
	return c
}

// currencySymbol 币种符号（未知币种直接显示代码）。
func currencySymbol(c string) string {
	switch normalizeCurrency(c) {
	case "USD":
		return "$"
	case "CNY", "RMB":
		return "¥"
	default:
		return ""
	}
}

// FormatCost 把金额格式化为便于阅读的短字符串。
//
// 单请求金额通常很小（$0.0001 量级），因此按数量级切换精度；
// 未知币种会带上币种代码，避免「看不出是美元还是人民币」。
func FormatCost(amount float64, currency string) string {
	cur := normalizeCurrency(currency)
	sym := currencySymbol(cur)
	if sym == "" {
		sym = cur + " "
	}
	switch {
	case amount <= 0:
		return ""
	case amount < 0.000001:
		return fmt.Sprintf("%s%.2e", sym, amount)
	case amount < 0.01:
		return fmt.Sprintf("%s%.6f", sym, amount)
	case amount < 1:
		return fmt.Sprintf("%s%.4f", sym, amount)
	default:
		return fmt.Sprintf("%s%.2f", sym, amount)
	}
}

// validatePricing 校验并规范化价格表：
// 丢弃空 Match / 负单价；同一 Match 后者覆盖前者；币种归一化。
func validatePricing(t PricingTable) (PricingTable, error) {
	seen := make(map[string]int, len(t.Rules))
	out := PricingTable{Rules: make([]PriceRule, 0, len(t.Rules))}
	for _, r := range t.Rules {
		r.Match = strings.TrimSpace(r.Match)
		if r.Match == "" {
			continue
		}
		// 负价没有意义（且会让「应收费」变成「应退款」），直接丢弃。
		if r.InputPerMTok < 0 || r.OutputPerMTok < 0 || r.CachedInputPerMTok < 0 {
			continue
		}
		r.Currency = normalizeCurrency(r.Currency)
		if idx, ok := seen[r.Match]; ok {
			out.Rules[idx] = r // 后者覆盖
			continue
		}
		seen[r.Match] = len(out.Rules)
		out.Rules = append(out.Rules, r)
	}
	if len(out.Rules) == 0 {
		return PricingTable{}, fmt.Errorf("价格表为空或不含有效规则")
	}
	return out, nil
}

// LoadPricingTable 从磁盘加载价格表；文件不存在时写出默认示例表并返回它。
//
// 读盘失败（损坏 / 权限）不阻断应用：退回默认表，并把原因记录到
// load err（`PricingStatus` 可查询），避免「价格不显示但不知道为什么」。
func LoadPricingTable() PricingTable {
	path, err := pricingPath()
	if err != nil {
		setPricingCache(PricingTable{}, "", err.Error())
		return PricingTable{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// 首次运行：写出示例表，方便用户发现并校准。
		def := DefaultPricing()
		if werr := writePricingFile(path, def); werr != nil {
			setPricingCache(def, path, fmt.Sprintf("写出示例价格表失败: %v", werr))
			return def
		}
		setPricingCache(def, path, "")
		return def
	}
	var t PricingTable
	// 容忍 BOM（记事本 / PS 5.1 常见），与 config.json 同一处理。
	if err := json.Unmarshal(stripUTF8BOM(data), &t); err != nil {
		def := DefaultPricing()
		setPricingCache(def, path, fmt.Sprintf("pricing.json 解析失败（已用默认示例表）: %v", err))
		return def
	}
	valid, verr := validatePricing(t)
	if verr != nil {
		def := DefaultPricing()
		setPricingCache(def, path, fmt.Sprintf("pricing.json 无效（已用默认示例表）: %v", verr))
		return def
	}
	setPricingCache(valid, path, "")
	return valid
}

// writePricingFile 原子写价格表（复用 atomicWriteFile，避免半截文件）。
func writePricingFile(path string, t PricingTable) error {
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicWriteFile(path, data, 0o600)
}

func setPricingCache(t PricingTable, path, errMsg string) {
	pricingCache.mu.Lock()
	pricingCache.table = t
	pricingCache.path = path
	pricingCache.err = errMsg
	pricingCache.mu.Unlock()
}

// currentPricing 返回缓存的价格表（未加载时惰性加载）。
func currentPricing() PricingTable {
	pricingCache.mu.RLock()
	t := pricingCache.table
	pricingCache.mu.RUnlock()
	if t.Rules != nil {
		return t
	}
	return LoadPricingTable()
}

// PricingStatus 价格表状态（供 Wails 绑定展示：规则数 / 路径 / 加载错误）。
type PricingStatus struct {
	Rules    []PriceRule `json:"rules"`
	Path     string      `json:"path"`
	LoadErr  string      `json:"loadErr,omitempty"`
	Currency string      `json:"currency"` // 主币种（取第一条规则的币种，便于 UI 提示）
}

// ReloadPricing 重新读盘（用户手改 pricing.json 后无需重启）。
func (c *ChatService) ReloadPricing() PricingStatus {
	LoadPricingTable()
	return c.PricingInfo()
}

// PricingInfo 返回当前价格表状态（Wails 绑定）。
func (c *ChatService) PricingInfo() PricingStatus {
	t := currentPricing()
	pricingCache.mu.RLock()
	path, errMsg := pricingCache.path, pricingCache.err
	pricingCache.mu.RUnlock()
	cur := defaultCurrency
	if len(t.Rules) > 0 {
		cur = normalizeCurrency(t.Rules[0].Currency)
	}
	return PricingStatus{Rules: t.Rules, Path: path, LoadErr: errMsg, Currency: cur}
}

// matchRule 按「精确 → 前缀通配（最长优先）→ 全通配」挑选规则。
//
// 最长前缀优先是必需的：同时存在 `deepseek-*` 与 `deepseek-reasoner-*` 时，
// 更具体的那条必须胜出，否则价格会被更宽的规则静默覆盖。
func (t PricingTable) matchRule(model string) (PriceRule, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return PriceRule{}, false
	}
	// 1) 精确
	for _, r := range t.Rules {
		if r.Match == model {
			return r, true
		}
	}
	// 2) 前缀通配，最长优先
	var best PriceRule
	bestLen := -1
	found := false
	for _, r := range t.Rules {
		if !strings.HasSuffix(r.Match, "*") {
			continue
		}
		prefix := strings.TrimSuffix(r.Match, "*")
		if prefix == "" {
			continue // "*" 单独作为兜底，见 3)
		}
		if strings.HasPrefix(model, prefix) && len(prefix) > bestLen {
			best, bestLen, found = r, len(prefix), true
		}
	}
	if found {
		return best, true
	}
	// 3) 全通配兜底
	for _, r := range t.Rules {
		if r.Match == "*" {
			return r, true
		}
	}
	return PriceRule{}, false
}

// EstimateCost 按价格表计算一次请求的估算金额。
//
// 返回 ok=false 表示「该模型没有匹配的价格规则」或「单价为 0」——
// 此时调用方应**不显示金额**，而不是显示 0（0 会被误读为「免费」）。
//
// 计算口径：
//
//	未命中缓存输入 = max(prompt - cached, 0)
//	金额 = 未命中输入/1e6*输入价 + 命中输入/1e6*缓存价 + 输出/1e6*输出价
//
// 缓存价缺省时按输入价计（偏保守）。
func (t PricingTable) EstimateCost(model string, u *usageInfo) (float64, string, bool) {
	if isZeroUsage(u) {
		return 0, "", false
	}
	r, ok := t.matchRule(model)
	if !ok {
		return 0, "", false
	}
	if r.InputPerMTok == 0 && r.OutputPerMTok == 0 {
		return 0, "", false // 单价未填（示例表里的占位规则），不显示金额
	}
	cached := u.CachedTokens
	if cached < 0 {
		cached = 0
	}
	if cached > u.PromptTokens {
		cached = u.PromptTokens // 脏数据防御：命中数不可能超过输入总数
	}
	uncached := u.PromptTokens - cached
	cachedPrice := r.CachedInputPerMTok
	if cachedPrice <= 0 {
		cachedPrice = r.InputPerMTok // 未配置缓存价 → 按全价（保守，不低估）
	}
	cost := float64(uncached)/1e6*r.InputPerMTok +
		float64(cached)/1e6*cachedPrice +
		float64(u.CompletionTokens)/1e6*r.OutputPerMTok
	if cost <= 0 {
		return 0, "", false
	}
	return cost, normalizeCurrency(r.Currency), true
}

// annotateUsageCost 给 usage 补齐估算金额（就地写入 Cost/Currency）。
// 匹配不到规则时**保持零值**：usage_json 里就不会出现 cost 字段，
// UI 也就不会显示金额，符合「不编造」原则。
func annotateUsageCost(model string, u *usageInfo) {
	if u == nil {
		return
	}
	if cost, cur, ok := currentPricing().EstimateCost(model, u); ok {
		u.Cost = cost
		u.Currency = cur
	}
}

// sortedRuleMatches 仅用于测试/调试：返回某模型会命中的规则下标。
func (t PricingTable) sortedRuleMatches(model string) []int {
	var idx []int
	for i, r := range t.Rules {
		if r.Match == model {
			idx = append(idx, i)
		}
	}
	sort.Ints(idx)
	return idx
}
