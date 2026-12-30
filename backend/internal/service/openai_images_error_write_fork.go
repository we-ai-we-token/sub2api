package service

import "github.com/gin-gonic/gin"

// 二开：/v1/images 上通用错误出口 handleErrorResponse 写错误响应的方式保持合并前。
//
// 生图里只有二开 codex images 端点的流式出口（forwardOpenAIImagesOAuthStreaming）走这个通用出口。
// 上游 v0.2.33 改了它最后一步怎么写：
//
//   - 6c2ff57bc：响应头已经按 text/event-stream 提交时，错误不再写成 JSON 体，改成一帧
//     event: response.failed。流式生图排队等并发槽位时会先发 ping（":\n\n"）并按 200 提交响应头，之后
//     上游再报错（400 / 404 / 408 / 409 / 422、cyber_policy、错误透传规则等），客户端收到的就从
//     「ping + JSON 错误体」变成「ping + response.failed 帧」：多一个随机 resp_ id，丢掉 param 和原始 type。
//     业务要求原样返回的 408 也在其中。
//   - 3b3d5e74b：写 JSON 之前强制把 Content-Type 设成 application/json。合并前由 c.JSON 写，响应头里已有
//     Content-Type 时不覆盖：第一个号 200 但没出图（头已写成 text/event-stream、还没提交），换到第二个号
//     报错时，客户端看到的一直是 text/event-stream。
//
// 按「生图链路既有行为逐字节保持」，带生图标记（MarkOpenAIImagesLegacyRetryAfter，两个生图 handler 在入口打）
// 的请求保持合并前写法，其余链路跟随上游。
//
// hook 两处：
//   - openai_compact_stream_bridge.go isOpenAISSEStreamCommitted：看完 compact 心跳（合并前就看）之后，
//     生图请求返回 false。handleErrorResponse 的几个写出口都靠它决定写不写帧，一处就够；
//   - openai_gateway_upstream_errors.go writeOpenAIJSONOrCommittedSSEError 里设 Content-Type 的那一行。
//
// 想让生图跟随上游：删掉第一处那个 if，把第二处换回
// c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")。

// setOpenAIErrorResponseJSONContentType 是 writeOpenAIJSONOrCommittedSSEError 写 JSON 之前那一行：生图请求
// 不动响应头（合并前没有这一步），其余链路与上游相同。
func setOpenAIErrorResponseJSONContentType(c *gin.Context) {
	if OpenAIImagesLegacyRetryAfter(c) {
		return
	}
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
}
