package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
)

// 二开：gemini 平台 /v1/chat/completions 的请求侧策略，在 ForwardAsChatCompletions 里
// 共用转换（chatCompletionsToResponses → ResponsesToAnthropicRequest）之后、序列化之前调用一次。
//
//  1. 输出上限。共用的 ResponsesToAnthropicRequest 在客户端没给上限时写死 max_tokens=8192
//     （Anthropic 要求必填，共用函数不能改），这个值会一路变成 Gemini 的 maxOutputTokens，
//     思考模型（Gemini 4）难题光思考就超过 8192，客户拿到空回答（finishReason=MAX_TOKENS）。
//     这里改成：客户端没给 max_tokens / max_completion_tokens 时不写 maxOutputTokens，交给上游
//     按模型上限；给了就照原值透传（不套转 Responses 时的 gateway.min_output_tokens 下限，
//     那是给 OpenAI 上游用的）。取值优先级与共用转换一致：max_completion_tokens 只要出现就以它为准，
//     ≤0 视为没给。
//  2. 标记本次请求可以在流式响应里转发上游的 SSE 保活注释（见 gemini_chat_completions_keepalive_fork.go）。
//  3. 生图模型打「响应保持合并前字节」标记（见 gemini_chat_completions_image_legacy_fork.go）。
//
// 生图模型两条都不做，保持原有行为逐字节不变（缺省 8192 + 下限；上游注释照旧丢弃），
// 并撤销上游 v0.2.27 在共用转换里新加的 thinking budget 抬高（见 geminiChatCompatLegacyImageMaxTokens）。
// 判定看三个名字：渠道映射前客户端发的名字、渠道映射后的名字、账号映射后的名字。
func geminiChatCompatApplyForkRequestPolicy(c *gin.Context, account *Account, req *apicompat.ChatCompletionsRequest, responsesReq *apicompat.ResponsesRequest, anthropicReq *apicompat.AnthropicRequest) {
	if req == nil || anthropicReq == nil {
		return
	}
	if geminiChatCompatImageModelRequest(c, account, req.Model) {
		if c != nil {
			c.Set(geminiChatCompatKeepaliveContextKey, false)
		}
		markGeminiChatCompatLegacyImageResponse(c, true)
		anthropicReq.MaxTokens = geminiChatCompatLegacyImageMaxTokens(responsesReq, anthropicReq.MaxTokens)
		return
	}
	if c != nil {
		c.Set(geminiChatCompatKeepaliveContextKey, true)
	}
	markGeminiChatCompatLegacyImageResponse(c, false)
	limit := req.MaxTokens
	if req.MaxCompletionTokens != nil {
		limit = req.MaxCompletionTokens
	}
	if limit != nil && *limit > 0 {
		anthropicReq.MaxTokens = *limit
		return
	}
	// convertClaudeGenerationConfig 只在 max_tokens > 0 时写 maxOutputTokens。
	anthropicReq.MaxTokens = 0
}

// geminiChatCompatLegacyImageMaxTokens 给生图模型还原 v0.2.27 之前共用转换算出的 max_tokens：
// Responses 的 max_output_tokens（转 Responses 时已套 gateway.min_output_tokens 下限）> 0 就用它，否则缺省 8192。
//
// 上游 v0.2.27（e40a84eda）在共用的 ResponsesToAnthropicRequest 末尾加了 ensureMaxTokensAboveThinkingBudget：
// thinking 开启且 max_tokens ≤ budget 时把 max_tokens 抬到 budget+1000。chat/completions 带 low 以外的
// reasoning_effort 都会开 thinking，生图模型的 maxOutputTokens 因此从 8192 或客户端值变成 5096（medium）/
// 11240（high、none、minimal）/ 33768（xhigh、max），违反生图链路逐字节不变的约定，这里改回去。
// 上游的抬高只改 max_tokens，thinking 等其它字段与合并前相同，不用动。
//
// 缺省 8192 与共用转换里的那行一致，由 apicompat 的 TestResponsesToAnthropicRequestKeepsSharedDefaultMaxTokens 钉住；
// 上游哪天改了缺省值，那条用例先红，再回来决定生图要不要跟。responsesReq 为 nil（只有测试会这样调）时不动。
func geminiChatCompatLegacyImageMaxTokens(responsesReq *apicompat.ResponsesRequest, current int) int {
	if responsesReq == nil {
		return current
	}
	if responsesReq.MaxOutputTokens != nil && *responsesReq.MaxOutputTokens > 0 {
		return *responsesReq.MaxOutputTokens
	}
	return geminiChatCompatLegacyDefaultMaxTokens
}

// geminiChatCompatLegacyDefaultMaxTokens 是共用 ResponsesToAnthropicRequest 在客户端没给上限时写的缺省值。
const geminiChatCompatLegacyDefaultMaxTokens = 8192

// geminiChatCompatImageModelRequest 判断请求是否落在生图模型上，任一名字命中即算：
//   - model：渠道映射后的名字（handler 用 ReplaceModelInBody 改过请求体）；
//   - ctxkey.Model：渠道映射前客户端发的名字（handler 的生图门禁也看它）；
//   - 账号映射后的名字（OAuth 账号转发时不做账号映射，多看一个名字只会更保守）。
func geminiChatCompatImageModelRequest(c *gin.Context, account *Account, model string) bool {
	candidates := []string{model}
	if c != nil && c.Request != nil {
		if requested, ok := c.Request.Context().Value(ctxkey.Model).(string); ok && requested != "" {
			candidates = append(candidates, requested)
		}
	}
	if account != nil {
		candidates = append(candidates, account.GetMappedModel(model))
	}
	for _, name := range candidates {
		if isGeminiImageOutputModel(name) || isImageGenerationModel(name) {
			return true
		}
	}
	return false
}
