package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
)

// geminiResponsesCompatImageModelMessage 是 gemini 平台 /v1/responses 拒绝生图模型时的错误文案。
const geminiResponsesCompatImageModelMessage = "Gemini image models are not supported on /v1/responses; use /v1/images/generations or /v1beta"

// 二开：gemini 平台 /v1/responses 的请求侧策略，在上游 ForwardAsResponses 里共用转换
// （ResponsesToAnthropicRequest）之后、序列化之前调用一次，与 chat/completions 的
// geminiChatCompatApplyForkRequestPolicy 同口径。返回 true 表示调用方应回 400 并结束本次请求。
//
//  1. 生图模型直接拒绝（2026-12-07 用户决定）：v0.2.28 之前 gemini 分组的 /v1/responses 走的是
//     Anthropic 链路，生图从来没有成功过；上游新链路流式会丢图却照样按张计费，store 默认 true
//     还会把含 base64 的回包写进 Redis。这里在出网、计费、写 Responses 状态之前返回，
//     调用方用上游的 writeGeminiResponsesError 写 400，ForwardResult 为 nil 不计费。
//     判定与 chat 相同，看三个名字：渠道映射前客户端发的名字（ctxkey.Model）、渠道映射后的名字、
//     账号映射后的名字（geminiChatCompatImageModelRequest）。
//  2. 输出上限：共用转换在客户端没给 max_output_tokens 时写死 8192，开思考时还会按 budget 抬高
//     （v0.2.27 ensureMaxTokensAboveThinkingBudget），一路变成 Gemini 的 maxOutputTokens，
//     思考模型（Gemini 4）难题会被截断成空回答。这里改成：没给（或 ≤0）就不写 maxOutputTokens，
//     交给上游按模型上限；给了就原值透传（不套 128 下限，也不跟着思考预算抬高）。
//  3. 标记本次请求可以在流式响应里转发上游的 SSE 保活注释（共用的
//     handleOpenAIStreamingResponseFromGemini 里的 newGeminiChatKeepaliveRelay 读这个标记，
//     开关仍是 gateway.gemini_chat_keepalive_enabled）。
//
// Gemini 4 思考档位与 xhigh 记录由共用的 forwardClaudeBodyAsOpenAI 里的二开 hook 负责，这里不用管。
func geminiResponsesCompatApplyForkRequestPolicy(c *gin.Context, account *Account, req *apicompat.ResponsesRequest, anthropicReq *apicompat.AnthropicRequest) bool {
	if req == nil || anthropicReq == nil {
		return false
	}
	if geminiChatCompatImageModelRequest(c, account, req.Model) {
		if c != nil {
			c.Set(geminiChatCompatKeepaliveContextKey, false)
		}
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		return true
	}
	if c != nil {
		c.Set(geminiChatCompatKeepaliveContextKey, true)
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		anthropicReq.MaxTokens = *req.MaxOutputTokens
		return false
	}
	// convertClaudeGenerationConfig 只在 max_tokens > 0 时写 maxOutputTokens。
	anthropicReq.MaxTokens = 0
	return false
}
