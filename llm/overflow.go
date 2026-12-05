package llm

import (
	"encoding/json"
	"math"

	"github.com/larryhou/llm-go/config"
)

// Overflow constants, aligned with packages/opencode/src/session/overflow.ts
// and packages/opencode/src/session/compaction.ts.
const (
	CompactionBuffer             = config.DefaultCompactionBuffer // 20_000 tokens reserved
	PruneMinimum                 = 20_000
	PruneProtect                 = 40_000
	ToolOutputMaxCharsCompaction = 2_000
	MinPreserveRecentTokens      = config.DefaultCompactionMinPreserveTokens // 2_000
)

// Model describes a provider model's limits and capabilities.
// Subset of provider.Model used by overflow calculations.
type Model struct {
	ID         string
	ProviderID string
	APIID      string // model ID sent to the provider API
	Limit      ModelLimit
	Cost       ModelCost
	Options    map[string]any
}

// ModelLimit holds context window constraints.
// Aligned with Provider.Model.limit in provider.ts.
type ModelLimit struct {
	Context int  // total context window tokens
	Input   *int // if set, max input tokens (separate from output)
	Output  int  // max output tokens
}

// ModelCost holds per-token pricing.
type ModelCost struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// MaxOutputTokens returns the effective max output token count for this model.
// Mirrors ProviderTransform.maxOutputTokens: min(model.limit.output, 32000).
// When Output is unset (0), falls back to 4096 to avoid silently disabling
// compaction and sending 0 as max_tokens to the provider.
func MaxOutputTokens(m Model) int {
	const (
		cap      = 32_000
		fallback = 4_096
	)
	if m.Limit.Output <= 0 {
		return fallback
	}
	if m.Limit.Output < cap {
		return m.Limit.Output
	}
	return cap
}

// Usable computes the number of input tokens available before compaction triggers.
// Aligned with packages/opencode/src/session/overflow.ts usable().
//
//	reserved = cfg.compaction.reserved ?? min(20_000, maxOutputTokens(model))
//	if model.limit.input: return max(0, model.limit.input - reserved)
//	else:                  return max(0, model.limit.context - maxOutputTokens(model))
func Usable(m Model, cfg *config.Info) int {
	if m.Limit.Context == 0 {
		return 0
	}

	reserved := CompactionBuffer
	if cfg != nil && cfg.Compaction != nil && cfg.Compaction.Reserved != nil {
		reserved = *cfg.Compaction.Reserved
	} else {
		if maxOut := MaxOutputTokens(m); maxOut < reserved {
			reserved = maxOut
		}
	}

	if m.Limit.Input != nil {
		v := *m.Limit.Input - reserved
		return max(0, v)
	}
	v := m.Limit.Context - MaxOutputTokens(m)
	return max(0, v)
}

// IsOverflow returns true if the token usage has reached the usable limit.
// Aligned with packages/opencode/src/session/overflow.ts isOverflow().
func IsOverflow(usage TokenUsage, m Model, cfg *config.Info) bool {
	if cfg != nil && cfg.Compaction != nil && cfg.Compaction.Auto != nil && !*cfg.Compaction.Auto {
		return false
	}
	if m.Limit.Context == 0 {
		return false
	}
	count := usage.Effective()
	return count >= Usable(m, cfg)
}

// PreserveRecentBudget returns the token budget for preserving recent turns verbatim.
// Aligned with packages/opencode/src/session/compaction.ts preserveRecentBudget().
//
//	cfg.preserve_recent_tokens ?? max(2000, floor(usable * 0.5))
//
// The default keeps half the usable context verbatim so recent task details
// survive compaction. An explicit preserve_recent_tokens value can still set a
// smaller or larger fixed budget.
func PreserveRecentBudget(m Model, cfg *config.Info) int {
	if cfg != nil && cfg.Compaction != nil && cfg.Compaction.PreserveRecentTokens != nil {
		return *cfg.Compaction.PreserveRecentTokens
	}
	usable := Usable(m, cfg)
	budget := int(math.Floor(float64(usable) * 0.5))
	budget = max(budget, MinPreserveRecentTokens)
	return budget
}

// EstimateRequestTokens estimates the number of tokens in a request by JSON-serialising
// the system, messages, and tool definitions and dividing by 4 (chars-per-token heuristic).
//
// Aligned with packages/core/src/session/compaction.ts compactIfNeeded():
//
//	estimate({ system: request.system, messages: request.messages, tools: request.tools })
//	where Token.estimate(text) = text.length / 4
//
// Used by IsRequestOverflow to detect overflow before sending the request,
// catching cases that IsOverflow (usage-based) misses:
//   - large system prompts or tool schema additions mid-session
//   - growing tool outputs that haven't triggered a step-finish yet
func EstimateRequestTokens(system []string, messages []Message, tools any) int {
	payload := struct {
		System   []string  `json:"system"`
		Messages []Message `json:"messages"`
		Tools    any       `json:"tools,omitempty"`
	}{
		System:   system,
		Messages: messages,
		Tools:    tools,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return 0
	}
	return len(b) / 4
}

// IsRequestOverflow returns true if the estimated request body token count
// reaches or exceeds the usable context limit.
//
// Aligned with packages/core/src/session/compaction.ts compactIfNeeded():
//
//	estimate({system, messages, tools}) >= context - max(output, buffer)
//
// This is a pre-send check that catches overflow before the LLM call, avoiding
// a round-trip to the provider that would return an error anyway.
func IsRequestOverflow(system []string, messages []Message, tools any, m Model, cfg *config.Info) bool {
	if cfg != nil && cfg.Compaction != nil && cfg.Compaction.Auto != nil && !*cfg.Compaction.Auto {
		return false
	}
	if m.Limit.Context == 0 {
		return false
	}
	estimated := EstimateRequestTokens(system, messages, tools)
	return estimated >= Usable(m, cfg)
}
