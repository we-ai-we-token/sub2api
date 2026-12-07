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
//
// 生图模型两条都不做，保持原有行为逐字节不变（缺省 8192 + 下限；上游注释照旧丢弃）。
// 判定看三个名字：渠道映射前客户端发的名字、渠道映射后的名字、账号映射后的名字。
func geminiChatCompatApplyForkRequestPolicy(c *gin.Context, account *Account, req *apicompat.ChatCompletionsRequest, anthropicReq *apicompat.AnthropicRequest) {
	if req == nil || anthropicReq == nil {
		return
	}
	if geminiChatCompatImageModelRequest(c, account, req.Model) {
		if c != nil {
			c.Set(geminiChatCompatKeepaliveContextKey, false)
		}
		return
	}
	if c != nil {
		c.Set(geminiChatCompatKeepaliveContextKey, true)
	}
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
