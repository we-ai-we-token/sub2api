package service

import (
	"context"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
)

// 二开：GeminiMessagesCompatService 转发的生图请求保持合并前的账号冷却。
//
// 上游 v0.2.33（93f713612）把 Gemini 在拒绝连接 / 无路由 / DNS 失败时的账号冷却从 10 分钟改成 30 秒；代理鉴权失败
// 仍是 10 分钟，EOF / reset / 超时仍不冷却。按「生图链路既有行为逐字节保持」（包括账号状态写入），生图请求保持
// 10 分钟，文本模型跟随上游。生产上有的号同时服务两类模型：SetTempUnschedulable 只延长不缩短，文本请求写的 30 秒
// 盖不掉生图请求写的 10 分钟。
//
// hook 四处：
//   - gemini_upstream_transport_error.go 取冷却时长的那一行；
//   - gemini_messages_compat_service.go 的 ForwardNative、Forward，gemini_chat_completions_compat_service.go 的
//     forwardClaudeBodyAsOpenAI：调 handleUpstreamTransportError 时给 ctx 打标记。
//
// 想让生图跟随上游：第一处换回 classifyUpstreamTransportError(err).cooldown()，后三处换回 ctx。
// /v1beta/interactions 没接：二开的生图能力本来就不覆盖这个入口。

// geminiForwardsImageRequest 判断正在转发的是不是生图请求。不另立名单，取现有两个口径的并集：
//   - IsGeminiImagesPassthroughModel：/v1beta 落生图记录的口径；
//   - isGeminiImageGenerationIntent：上游生图门禁的口径，另认 models/ 前缀、gemini-nano-banana-3-* 变体，以及
//     请求体要求输出图片（responseModalities / imageConfig）的请求。
//
// 任一名字命中即算。调用方传渠道映射后、账号映射后的名字，这里补上渠道映射前客户端发的名字（ctxkey.Model）。
// 账号映射后的别名（如 [A.s]nano-banana-pro）两个口径都不认，靠映射前的名字命中，不用为它们加名单。
func geminiForwardsImageRequest(c *gin.Context, geminiBody []byte, models ...string) bool {
	if c != nil && c.Request != nil {
		if requested, ok := c.Request.Context().Value(ctxkey.Model).(string); ok {
			models = append(models, requested)
		}
	}
	return slices.ContainsFunc(models, IsGeminiImagesPassthroughModel) ||
		isGeminiImageGenerationIntent(geminiBody, models...)
}

type geminiImageTransportCooldownKey struct{}

// geminiImageTransportCooldown 是合并前 gatewayTransportErrorTempUnschedDuration 的值。
const geminiImageTransportCooldown = 10 * time.Minute

// withGeminiImageTransportCooldown 给生图请求的 ctx 打标记，文本请求原样返回。
func withGeminiImageTransportCooldown(ctx context.Context, c *gin.Context, geminiBody []byte, models ...string) context.Context {
	if !geminiForwardsImageRequest(c, geminiBody, models...) {
		return ctx
	}
	return context.WithValue(ctx, geminiImageTransportCooldownKey{}, true)
}

// geminiTransportCooldown 返回传输层失败后账号停调多久：带标记的请求照合并前的写法，只要不是瞬时故障就停
// 10 分钟；其余用上游的时长。
func geminiTransportCooldown(ctx context.Context, class upstreamTransportErrorClass) time.Duration {
	if class != upstreamTransportTransient && ctx.Value(geminiImageTransportCooldownKey{}) != nil {
		return geminiImageTransportCooldown
	}
	return class.cooldown()
}
