package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// 二开：gemini 平台兼容入口（/v1/chat/completions、/v1/messages 及其签名降级重试）上 Gemini 4
// 的思考档位。
//
// 上游的 geminiThinkingLevelFor 对 Gemini 4 只放行 carbon 的 medium（其余抬成 high），并把
// xhigh / max 一律压成 high。gemini-go 上 Gemini 4 实际支持的档位（不支持的档位上游直接 400）：
//
//	gemini-4-argon、gemini-4-carbon   : low / medium / high
//	gemini-4-neon、gemini-4-hydrogen  : low / medium / high / xhigh
//
// 都不支持 minimal，都不接受 thinkingBudget（Gemini 4 一律走 thinkingLevel，上游函数本来就不会给它写预算）。
//
// 只覆写上面这四个模型名；带档位后缀的名字（如 gemini-4-neon-high）、其它 gemini-4 变体、其它模型
// 以及 antigravity 共用的 applyGeminiCompatThinkingConfig 都保持原样。

// applyGeminiPlatformCompatThinkingConfig 是 gemini 平台兼容入口对 applyGeminiCompatThinkingConfig
// 的包装：先按上游规则写思考参数，再对 Gemini 4 把 thinkingLevel 换成该模型支持的档位。
// 上游没有写 thinkingLevel（未指定档位、交给上游默认）时不补写。
func applyGeminiPlatformCompatThinkingConfig(geminiReq, claudeBody []byte, upstreamModel string, includeThoughts bool) []byte {
	out := applyGeminiCompatThinkingConfig(geminiReq, claudeBody, upstreamModel, includeThoughts)
	known, supportsXHigh := gemini4ThinkingModel(upstreamModel)
	if !known || !gjson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel").Exists() {
		return out
	}
	if level := gemini4ThinkingLevelFor(claudeBody, supportsXHigh); level != "" {
		out = setGeminiThinkingField(out, "thinkingLevel", level)
	}
	return out
}

// gemini4ThinkingModel 判断上游模型名是不是档位表里的 Gemini 4 模型（精确匹配，兼容大小写与
// models/ 前缀），以及它是否支持 xhigh。
func gemini4ThinkingModel(model string) (known bool, supportsXHigh bool) {
	switch strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/") {
	case "gemini-4-argon", "gemini-4-carbon":
		return true, false
	case "gemini-4-neon", "gemini-4-hydrogen":
		return true, true
	default:
		return false, false
	}
}

// gemini4ThinkingLevelFor 把 Anthropic 形态请求体里的思考意图映射成 Gemini 4 的 thinkingLevel；
// 返回空串表示未指定档位。
//
//	thinking.type=disabled、effort none / minimal / low  → low
//	effort medium                                         → medium
//	effort high                                           → high
//	effort xhigh / max                                    → 支持 xhigh 的模型发 xhigh，否则 high
//	未给可识别的 effort 时按 budget_tokens 推档（与 geminiThinkingLevelFor 相同：≤1024 low，
//	≤8192 medium，其余 high），推出来的档位同样过上面这张表。
//
// chat/completions 的 reasoning_effort=xhigh 到这里已经被共用转换改写成 output_config.effort=max。
func gemini4ThinkingLevelFor(claudeBody []byte, supportsXHigh bool) string {
	intent := parseClaudeThinkingIntent(claudeBody)
	tier := intent.tier
	if tier == "" && intent.budgetTokens > 0 {
		switch {
		case intent.budgetTokens <= 1024:
			tier = "low"
		case intent.budgetTokens <= 8192:
			tier = "medium"
		default:
			tier = "high"
		}
	}
	switch tier {
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		if supportsXHigh && claudeEffortRequestsXHigh(claudeBody) {
			return "xhigh"
		}
		return "high"
	default:
		return ""
	}
}

// claudeEffortRequestsXHigh 判断 output_config.effort 是否为 xhigh / max（parseClaudeThinkingIntent
// 把它们和 high 归成同一档，这里把区别找回来）。
func claudeEffortRequestsXHigh(claudeBody []byte) bool {
	switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(claudeBody, "output_config.effort").String())) {
	case "xhigh", "max":
		return true
	default:
		return false
	}
}

// extractGeminiPlatformReasoningEffort 是 gemini 平台各入口记录实际转发档位
// （usage_logs.reasoning_effort，也是计费倍率的 key）用的包装：在上游
// extractGeminiReasoningEffortFromBody 认的 minimal / low / medium / high 之外，
// 只在「gemini 平台账号 + 映射后的上游模型是支持 xhigh 的 Gemini 4（neon / hydrogen）」时再认 xhigh。
// 其余情况与上游函数完全相同：antigravity 平台账号（其 API Key 账号的原生 /v1beta 也走 ForwardNative）、
// 非 Gemini 4 模型、生图模型带 xhigh 时仍记空，记录与计费都不变。
func extractGeminiPlatformReasoningEffort(account *Account, body []byte, upstreamModel string) *string {
	if effort := extractGeminiReasoningEffortFromBody(body); effort != nil {
		return effort
	}
	if account == nil || account.Platform != PlatformGemini {
		return nil
	}
	if _, supportsXHigh := gemini4ThinkingModel(upstreamModel); !supportsXHigh {
		return nil
	}
	config := gjson.GetBytes(body, "generationConfig")
	if !config.Exists() {
		config = gjson.GetBytes(body, "generation_config")
	}
	thinking := config.Get("thinkingConfig")
	if !thinking.Exists() {
		thinking = config.Get("thinking_config")
	}
	level := thinking.Get("thinkingLevel")
	if !level.Exists() {
		level = thinking.Get("thinking_level")
	}
	if strings.ToLower(strings.TrimSpace(level.String())) != "xhigh" {
		return nil
	}
	effort := "xhigh"
	return &effort
}
