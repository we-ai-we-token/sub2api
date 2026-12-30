package service

import (
	"encoding/json"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
)

// 二开：gemini 平台 /v1/chat/completions 的生图模型保持 v0.2.28 之前的请求 / 响应字节。
//
// 上游 v0.2.28（5431848d9 等）把 gemini chat 链路改成经 Responses 中转，并在共用转换里加了
// Google 搜索与缓存口径。对生图模型，客户端能看到的变化有三处（两棵树比对 U4 + 读代码）：
//  1. 请求侧（apicompat.convertChatToolsToResponses）：tools 里 web_search_preview / web_search_* /
//     google_search，以及顶层 web_search_options，合并前直接丢弃，合并后都变成 googleSearch 发给上游。
//     合并前只有 type 恰好是 web_search 的 tool 会变成 googleSearch。
//  2. 响应侧 grounding：上游带 groundingMetadata 时，非流式 message 多出 annotations（url_citation），
//     流式多一个 annotations 分片。合并前完全忽略 groundingMetadata。
//  3. 响应侧缓存口径（非流式）：convertGeminiToClaudeMessage 新写 cache_read_input_tokens，
//     usage 从 prompt_tokens=不含缓存 变成 含缓存 + prompt_tokens_details.cached_tokens。
//     usage_logs / 计费不变（ClaudeUsage 与合并前相同）。
//
// 上游 v0.2.33（5fefd86d1）又加了一处：流式里思考被正文或工具调用隔开时，后一段 reasoning_content 前面补一个空行；
// 合并前各段直接相连。非流式本来就不输出思考内容，不受影响。
//
// 生图模型的判定与 max_tokens 策略同口径（geminiChatCompatImageModelRequest，三个名字任一命中），
// 由已有的 geminiChatCompatApplyForkRequestPolicy 在 gin context 上打标记；文本模型照走上游。
//
// hook 行（每处一行）：gemini_chat_completions_compat_service.go
//   - ForwardAsChatCompletions：chatCompletionsToResponses 之前 geminiChatCompatLegacyImageWebSearch；
//   - forwardClaudeBodyAsOpenAI 的 useUpstreamStream 分支、handleOpenAINonStreamingResponseFromGemini：
//     geminiResponseToResponses 换成 geminiResponseToResponsesForkChat；
//   - handleOpenAIStreamingResponseFromGemini：groundingInfo 经 geminiChatCompatForkStreamGrounding；
//     ResponsesEventToChatChunks 之前 geminiChatCompatForkJoinReasoning，想让思考分段跟随上游就删掉这一行。
//
// 未处理（读代码可见、两棵树未覆盖，见合并报告）：共用 Claude→Gemini 转换里 document → inlineData、
// tool_result is_error → error、历史思考签名回传、functionResponse 按调用顺序重排。
const geminiChatCompatLegacyImageResponseContextKey = "sub2api.fork.gemini_chat_legacy_image_response"

// geminiChatCompatLegacyImageWebSearch 在共用转换之前，按合并前的口径去掉生图模型请求里
// 合并前不会生效的搜索工具：type 以 web_search 开头但不等于 web_search 的、google_search，
// 以及 web_search_options（合并前请求结构里没有这个字段）。
func geminiChatCompatLegacyImageWebSearch(c *gin.Context, account *Account, req *apicompat.ChatCompletionsRequest) {
	if req == nil || !geminiChatCompatImageModelRequest(c, account, req.Model) {
		return
	}
	req.WebSearchOptions = nil
	if len(req.Tools) == 0 {
		return
	}
	kept := req.Tools[:0:0]
	for _, tool := range req.Tools {
		toolType := strings.ToLower(strings.TrimSpace(tool.Type))
		if (strings.HasPrefix(toolType, "web_search") && toolType != "web_search") || toolType == "google_search" {
			continue
		}
		kept = append(kept, tool)
	}
	req.Tools = kept
}

func markGeminiChatCompatLegacyImageResponse(c *gin.Context, legacy bool) {
	if c != nil {
		c.Set(geminiChatCompatLegacyImageResponseContextKey, legacy)
	}
}

func geminiChatCompatLegacyImageResponse(c *gin.Context, opts geminiOpenAIForwardOptions) bool {
	return c != nil && opts.protocol == geminiOpenAIProtocolChatCompletions && c.GetBool(geminiChatCompatLegacyImageResponseContextKey)
}

// geminiChatCompatForkStreamGrounding：生图模型的流式 chat 不输出 grounding（合并前没有）。
func geminiChatCompatForkStreamGrounding(c *gin.Context, opts geminiOpenAIForwardOptions, info *geminiGroundingInfo) *geminiGroundingInfo {
	if geminiChatCompatLegacyImageResponse(c, opts) {
		return nil
	}
	return info
}

// geminiChatCompatForkJoinReasoning：生图模型的流式 chat，各段思考直接相连。上游的 ReasoningJoiner 看到思考增量的
// OutputIndex / SummaryIndex 变了才补空行，这里把它们固定成同一段；转 chat 分片时这两个字段没有别的用途。-1 是上游
// 自己用来表示「不属于任何输出项」的值，不会和真实的 OutputIndex 撞上。
func geminiChatCompatForkJoinReasoning(c *gin.Context, opts geminiOpenAIForwardOptions, evt *apicompat.ResponsesStreamEvent) {
	if evt.Type == "response.reasoning_summary_text.delta" && geminiChatCompatLegacyImageResponse(c, opts) {
		evt.OutputIndex, evt.SummaryIndex = -1, 0
	}
}

// geminiResponseToResponsesForkChat：生图模型的非流式 chat 原样执行合并前的
// geminiResponseToChatCompletions（不含最后的 ResponsesToChatCompletions，由调用方照旧做）：
// 忽略 groundingMetadata、usage 不带 cache_read_input_tokens（usageOverride 分支照合并前总是写）。
func geminiResponseToResponsesForkChat(
	c *gin.Context,
	opts geminiOpenAIForwardOptions,
	geminiResp map[string]any,
	originalModel string,
	rawData []byte,
	usageOverride *ClaudeUsage,
) (*apicompat.ResponsesResponse, *ClaudeUsage, error) {
	if !geminiChatCompatLegacyImageResponse(c, opts) {
		return geminiResponseToResponses(geminiResp, originalModel, rawData, usageOverride)
	}
	claudeRespMap, usage := convertGeminiToClaudeMessage(geminiRespWithoutGrounding(geminiResp), originalModel, rawData, true)
	if usageMap, ok := claudeRespMap["usage"].(map[string]any); ok {
		delete(usageMap, "cache_read_input_tokens")
	}
	if usageOverride != nil && (usageOverride.InputTokens > 0 || usageOverride.OutputTokens > 0 || usageOverride.CacheReadInputTokens > 0) {
		usage = usageOverride
		if usageMap, ok := claudeRespMap["usage"].(map[string]any); ok {
			usageMap["input_tokens"] = usage.InputTokens
			usageMap["output_tokens"] = usage.OutputTokens
			usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
		}
	}

	claudeBytes, err := json.Marshal(claudeRespMap)
	if err != nil {
		return nil, nil, err
	}
	var anthropicResp apicompat.AnthropicResponse
	if err := json.Unmarshal(claudeBytes, &anthropicResp); err != nil {
		return nil, nil, err
	}
	return apicompat.AnthropicToResponsesResponse(&anthropicResp), usage, nil
}

// geminiRespWithoutGrounding 返回去掉 candidates[0].groundingMetadata 的浅拷贝（grounding 只看第一个候选）。
func geminiRespWithoutGrounding(resp map[string]any) map[string]any {
	candidates, ok := resp["candidates"].([]any)
	if !ok || len(candidates) == 0 {
		return resp
	}
	cand, ok := candidates[0].(map[string]any)
	if !ok {
		return resp
	}
	if _, has := cand["groundingMetadata"]; !has {
		return resp
	}
	candCopy := make(map[string]any, len(cand))
	for k, v := range cand {
		if k != "groundingMetadata" {
			candCopy[k] = v
		}
	}
	candidatesCopy := append([]any(nil), candidates...)
	candidatesCopy[0] = candCopy
	out := make(map[string]any, len(resp))
	for k, v := range resp {
		out[k] = v
	}
	out["candidates"] = candidatesCopy
	return out
}
