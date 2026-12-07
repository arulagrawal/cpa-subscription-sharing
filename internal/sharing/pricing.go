package sharing

import (
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Price is USD per million tokens. Cost only weighs one key's traffic against
// another's on the same connection, so relative accuracy is what matters.
type Price struct {
	Input      float64 `yaml:"input" json:"input"`
	Output     float64 `yaml:"output" json:"output"`
	CacheRead  float64 `yaml:"cache_read" json:"cache_read"`
	CacheWrite float64 `yaml:"cache_write" json:"cache_write"`
}

// fallbackPrice weighs unknown models like a mid-tier model, so they are never free.
var fallbackPrice = Price{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}

// defaultPricing is matched by the longest model-name substring.
var defaultPricing = map[string]Price{
	"claude-fable-5-2":  {Input: 8, Output: 40, CacheRead: 0.2, CacheWrite: 10},
	"claude-mythos-5-2": {Input: 8, Output: 40, CacheRead: 0.2, CacheWrite: 10},
	"claude-fable":      {Input: 10, Output: 50, CacheRead: 1, CacheWrite: 12.5},
	"claude-mythos":     {Input: 10, Output: 50, CacheRead: 1, CacheWrite: 12.5},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5},
	"claude-opus-5":     {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25},
	"claude-opus-4-5":   {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25},
	"claude-opus-4-6":   {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25},
	"claude-opus-4-7":   {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25},
	"claude-opus-4-8":   {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25},
	"claude-opus":       {Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75},
	"opus":              {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheRead: 0.1, CacheWrite: 2.5},
	"claude-sonnet-5":   {Input: 2, Output: 10, CacheRead: 0.2, CacheWrite: 2.5},
	"claude-sonnet":     {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
	"sonnet":            {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
	"claude-haiku-5-5":  {Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125},
	"claude-haiku":      {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25},
	"claude-3-5-haiku":  {Input: 0.8, Output: 4, CacheRead: 0.08, CacheWrite: 1},
	"haiku":             {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25},
	"gpt-5":             {Input: 1.25, Output: 10, CacheRead: 0.125},
	"gpt-5-mini":        {Input: 0.25, Output: 2, CacheRead: 0.025},
	"gpt-5-nano":        {Input: 0.05, Output: 0.4, CacheRead: 0.005},
	"codex":             {Input: 1.25, Output: 10, CacheRead: 0.125},
	"codex-mini":        {Input: 1.5, Output: 6, CacheRead: 0.375},
	"gpt-4.1":           {Input: 2, Output: 8, CacheRead: 0.5},
	"gpt-4o":            {Input: 2.5, Output: 10, CacheRead: 1.25},
	"o3":                {Input: 2, Output: 8, CacheRead: 0.5},
	"o4-mini":           {Input: 1.1, Output: 4.4, CacheRead: 0.275},
	"gemini-2.5-pro":    {Input: 1.25, Output: 10, CacheRead: 0.31},
	"gemini-3-pro":      {Input: 2, Output: 12, CacheRead: 0.2},
	"gemini-2.5-flash":  {Input: 0.3, Output: 2.5, CacheRead: 0.075},
	"gemini-flash-lite": {Input: 0.1, Output: 0.4, CacheRead: 0.025},
	"gemini":            {Input: 1.25, Output: 10, CacheRead: 0.31},
}

type pricing struct {
	patterns []string
	prices   map[string]Price
}

// newPricing merges operator overrides over the defaults.
func newPricing(overrides map[string]Price) pricing {
	prices := make(map[string]Price, len(defaultPricing)+len(overrides))
	for pattern, price := range defaultPricing {
		prices[pattern] = price
	}
	for pattern, price := range overrides {
		prices[strings.ToLower(strings.TrimSpace(pattern))] = price
	}
	patterns := make([]string, 0, len(prices))
	for pattern := range prices {
		patterns = append(patterns, pattern)
	}
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})
	return pricing{patterns: patterns, prices: prices}
}

func (p pricing) price(model string) Price {
	model = strings.ToLower(model)
	for _, pattern := range p.patterns {
		if strings.Contains(model, pattern) {
			return p.prices[pattern]
		}
	}
	return fallbackPrice
}

// cost weighs one request in USD. CPA reports InputTokens without cached tokens.
func (p pricing) cost(model string, detail pluginapi.UsageDetail) float64 {
	price := p.price(model)
	cacheRead := detail.CacheReadTokens
	if cacheRead == 0 {
		cacheRead = detail.CachedTokens
	}
	cacheWrite := price.CacheWrite
	if cacheWrite == 0 {
		cacheWrite = price.Input
	}
	return (float64(detail.InputTokens)*price.Input +
		float64(detail.OutputTokens)*price.Output +
		float64(cacheRead)*price.CacheRead +
		float64(detail.CacheCreationTokens)*cacheWrite) / 1e6
}
