package service

import (
	"context"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
)

// 二开：GeminiMessagesCompatService 转发的生图请求保持合并前的账号冷却与计量。上游 v0.2.33 改了三处共享代码：
//
//  1. 账号冷却（93f713612）：拒绝连接 / 无路由 / DNS 失败时，账号停调从 10 分钟改成 30 秒；代理鉴权失败仍是
//     10 分钟，EOF / reset / 超时仍不停调。生图请求保持 10 分钟，文本模型跟随上游。生产上有的号同时服务两类
//     模型：SetTempUnschedulable 只延长不缩短，文本请求写的 30 秒盖不掉生图请求写的 10 分钟。
//     hook 四处：gemini_upstream_transport_error.go 取冷却时长的那一行；ForwardNative、Forward（都在
//     gemini_messages_compat_service.go）和 forwardClaudeBodyAsOpenAI（gemini_chat_completions_compat_service.go）
//     调 handleUpstreamTransportError 时给 ctx 打标记。/v1beta/interactions 没接，二开的生图能力本来就不覆盖它。
//     跟随上游：第一处换回 classifyUpstreamTransportError(err).cooldown()，后三处换回 ctx。
//  2. 搜索计量（20af939ef）：分组配了搜索单价时，ForwardNative 从每个响应片段里取 candidates 数 Google 搜索次数。
//     gjson 会把取到的值整段拷贝，记下的搜索词还引用着这份拷贝，而一张图的响应就有几十 MB；没出图、只回了
//     文字的响应（NB3 / 2.1）还会加收搜索费。生图请求不做这个计量，照合并前只按图或 token 收费。
//     hook 一处：ForwardNative 里挂 observeGrounding 的条件。跟随上游：删掉最后一个条件。
//  3. 用量解析（519d6180c）：geminiUsageCounters.observe 开头加了整段 JSON 校验。大响应多扫一遍；上游回 200 但 JSON
//     不合法（被截断、字符串里有裸控制字符）时，用量从照记变成 0。改回只判空，文本链路一起回到合并前；上游同时
//     新增的 observeEnvelope 自己会校验，不受影响。
//     hook 一处：observe 的第一个判断。跟随上游：加回 || !gjson.ValidBytes(data)。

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
