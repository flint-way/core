package model

import (
	"encoding/json"
	"github.com/flint-way/core/agent/observability"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// ModelPrice 描述单个模型的每百万 Token 单价（美元）。
type ModelPrice struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
}

// PricingConfig 是 pricing.json 的根结构。
type PricingConfig struct {
	Models   map[string]ModelPrice `json:"models"`
	Patterns []PatternPrice        `json:"patterns,omitempty"`
}

// PatternPrice 一条正则价目规则。
type PatternPrice struct {
	Pattern string     `json:"pattern"`
	Price   ModelPrice `json:"price"`
}

// DefaultPricing 内置价目表。
var DefaultPricing = PricingConfig{
	Models: map[string]ModelPrice{
		"deepseek-chat":     {Input: 0.14, Output: 0.28, CacheRead: 0.014},
		"deepseek-reasoner": {Input: 0.55, Output: 2.19, CacheRead: 0.055},
		"gpt-4o":            {Input: 2.5, Output: 10, CacheRead: 1.25},
		"gpt-4o-mini":       {Input: 0.15, Output: 0.6, CacheRead: 0.075},
		"gpt-4.1":           {Input: 2.0, Output: 8, CacheRead: 0.5},
		"gpt-4.1-mini":      {Input: 0.4, Output: 1.6, CacheRead: 0.1},
		"gpt-4.1-nano":      {Input: 0.1, Output: 0.4, CacheRead: 0.025},
		"o3":                {Input: 2.0, Output: 8, CacheRead: 0.5},
		"o4-mini":           {Input: 1.1, Output: 4.4, CacheRead: 0.275},
		"claude-sonnet-4-5": {Input: 3.0, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
		"claude-opus-4-1":   {Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75},
		"claude-haiku-4-5":  {Input: 1.0, Output: 5, CacheRead: 0.1, CacheWrite: 1.25},
		"qwen-max":          {Input: 0.9, Output: 1.8},
		"qwen-plus":         {Input: 0.14, Output: 0.28},
		"qwen-turbo":        {Input: 0.03, Output: 0.06},
		"glm-4.5":           {Input: 0.6, Output: 2.2},
		"glm-4.5-air":       {Input: 0.2, Output: 1.1},
		"kimi-k2":           {Input: 0.6, Output: 2.5},
	},
	Patterns: []PatternPrice{
		{Pattern: `^gpt-4\.1-nano`, Price: ModelPrice{Input: 0.1, Output: 0.4, CacheRead: 0.025}},
		{Pattern: `^gpt-4\.1-mini`, Price: ModelPrice{Input: 0.4, Output: 1.6, CacheRead: 0.1}},
		{Pattern: `^gpt-4\.1`, Price: ModelPrice{Input: 2.0, Output: 8, CacheRead: 0.5}},
		{Pattern: `^gpt-4o-mini`, Price: ModelPrice{Input: 0.15, Output: 0.6, CacheRead: 0.075}},
		{Pattern: `^gpt-4o`, Price: ModelPrice{Input: 2.5, Output: 10, CacheRead: 1.25}},
		{Pattern: `^o4-mini`, Price: ModelPrice{Input: 1.1, Output: 4.4, CacheRead: 0.275}},
		{Pattern: `^o3`, Price: ModelPrice{Input: 2.0, Output: 8, CacheRead: 0.5}},
		{Pattern: `claude-opus`, Price: ModelPrice{Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75}},
		{Pattern: `claude-sonnet-4`, Price: ModelPrice{Input: 3.0, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}},
		{Pattern: `claude-3-5-haiku|claude-haiku`, Price: ModelPrice{Input: 0.8, Output: 4, CacheRead: 0.08, CacheWrite: 1}},
		{Pattern: `deepseek-reasoner|r1`, Price: ModelPrice{Input: 0.55, Output: 2.19, CacheRead: 0.055}},
		{Pattern: `deepseek-chat|deepseek-v3`, Price: ModelPrice{Input: 0.14, Output: 0.28, CacheRead: 0.014}},
		{Pattern: `qwen.*max`, Price: ModelPrice{Input: 0.9, Output: 1.8}},
		{Pattern: `qwen.*plus`, Price: ModelPrice{Input: 0.14, Output: 0.28}},
		{Pattern: `qwen.*turbo`, Price: ModelPrice{Input: 0.03, Output: 0.06}},
		{Pattern: `glm.*air`, Price: ModelPrice{Input: 0.2, Output: 1.1}},
		{Pattern: `glm`, Price: ModelPrice{Input: 0.6, Output: 2.2}},
		{Pattern: `kimi|moonshot`, Price: ModelPrice{Input: 0.6, Output: 2.5}},
		{Pattern: `gemini.*flash`, Price: ModelPrice{Input: 0.15, Output: 0.6}},
		{Pattern: `gemini.*pro`, Price: ModelPrice{Input: 1.25, Output: 5}},
	},
}

// Pricer 负责模型名 → 单价的解析，线程安全。
type Pricer struct {
	mu       sync.RWMutex
	models   map[string]ModelPrice
	patterns []PatternPrice
	regexes  []*regexp.Regexp
	source   string
}

// NewPricer 用内置价目表创建 Pricer。
func NewPricer() *Pricer { return newPricerFrom(DefaultPricing, "") }

func newPricerFrom(cfg PricingConfig, source string) *Pricer {
	p := &Pricer{source: source}
	p.models = make(map[string]ModelPrice, len(cfg.Models))
	for k, v := range cfg.Models {
		p.models[strings.ToLower(strings.TrimSpace(k))] = v
	}
	p.patterns = make([]PatternPrice, 0, len(cfg.Patterns))
	p.regexes = make([]*regexp.Regexp, 0, len(cfg.Patterns))
	for _, pp := range cfg.Patterns {
		re, err := regexp.Compile("(?i)" + pp.Pattern)
		if err != nil {
			continue
		}
		p.patterns = append(p.patterns, pp)
		p.regexes = append(p.regexes, re)
	}
	return p
}

// DefaultPricingPath 返回 ~/.flintway/pricing.json。
func DefaultPricingPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".flintway", "pricing.json")
	}
	return ""
}

// LoadPricing 读取 pricing.json 并与内置表合并。
func LoadPricing(path string) (*Pricer, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultPricingPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return NewPricer(), err
	}
	var cfg PricingConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return NewPricer(), err
	}
	merged := DefaultPricing
	merged.Models = make(map[string]ModelPrice, len(DefaultPricing.Models)+len(cfg.Models))
	for k, v := range DefaultPricing.Models {
		merged.Models[k] = v
	}
	for k, v := range cfg.Models {
		merged.Models[k] = v
	}
	merged.Patterns = append(append([]PatternPrice{}, cfg.Patterns...), DefaultPricing.Patterns...)
	return newPricerFrom(merged, path), nil
}

// Source 返回价目来源（文件路径或 "builtin"）。
func (p *Pricer) Source() string {
	if p == nil {
		return "builtin"
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.source == "" {
		return "builtin"
	}
	return p.source
}

// Lookup 返回模型单价；ok=false 表示未配置价目。
func (p *Pricer) Lookup(model string) (price ModelPrice, ok bool) {
	if p == nil {
		return ModelPrice{}, false
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ModelPrice{}, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if price, ok := p.models[m]; ok {
		return price, true
	}
	for i, re := range p.regexes {
		if re.MatchString(m) {
			return p.patterns[i].Price, true
		}
	}
	return ModelPrice{}, false
}

// CostUSD 按一次请求的 Usage 计算美元成本。
func (p *Pricer) CostUSD(model string, u observability.Usage) float64 {
	price, ok := p.Lookup(model)
	if !ok {
		return 0
	}
	cached := u.CachedPromptTokens()
	uncached := u.PromptTokens - cached
	if uncached < 0 {
		uncached = 0
	}
	cost := float64(uncached)*price.Input + float64(cached)*price.CacheRead +
		float64(u.CacheCreationInputTokens)*price.CacheWrite + float64(u.CompletionTokens)*price.Output
	return cost / 1e6
}

// EstimateCostUSD 对 Token 预算场景给出近似美元成本。
func (p *Pricer) EstimateCostUSD(model string, tokens int64) float64 {
	price, ok := p.Lookup(model)
	if !ok {
		return 0
	}
	in := float64(tokens) * 0.75
	out := float64(tokens) * 0.25
	return (in*price.Input + out*price.Output) / 1e6
}
