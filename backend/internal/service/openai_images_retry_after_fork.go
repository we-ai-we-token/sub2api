package service

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
)

// 二开：OpenAI / Gemini 分组的 /v1/images 链路保持 v0.2.27 之前的 Retry-After 行为。
//
// 上游 v0.2.27（e7f32da0a / 8aa5c2a4b）改了下发给客户端的 Retry-After：
//   - 换号耗尽（handler 的 handleFailoverExhausted）：合并前把上游 Retry-After 响应头原样透传
//     （任何状态码，过一遍安全校验）；合并后只认上游 429 且非 capacity shed，改为解析响应头 /
//     Retry-After-Ms / body 里的提示后取整，并封顶 gateway.retry_after_max_seconds（默认 300）。
//   - 无可用账号（classifyNoAccountErrorFromGin）：429/503 新增按调度冷却推算的 Retry-After。
//   - 通用错误出口 handleErrorResponse：上游 429 新增 Retry-After；账号停调换号那一支的
//     UpstreamFailoverError 新带上 ResponseHeaders（合并前为 nil）。
//
// 业务要求：生图链路上客户端能看到的东西（状态码、响应头、响应体每个字节、换号 / 重试、耗时）
// 一律与合并前相同。做法同 v0.2.24 的 408 hook——不模仿、不事后重建：/v1/images 的两个 handler
// （Images / GeminiImages）入口在 gin context 上打一个标记，各出口那一行看到标记就做出合并前的
// 那个判断，之后执行的就是合并前的那段代码；没有标记（文本链路、上游用例直接调共享函数）时
// 一律走上游新行为。
//
// hook 行（每处只改一行）：
//   - handler/openai_images.go、handler/gemini_images.go 入口：MarkOpenAIImagesLegacyRetryAfter(c)
//   - handler/openai_gateway_handler.go handleFailoverExhausted：applyOpenAIFailoverRetryAfter
//     （handler/openai_images_retry_after_fork.go，标记在时调合并前原样保留的 copyFailoverRetryAfter）
//   - handler/no_account_error.go classifyNoAccountErrorFromGin：applyNoAccountRetryAfter
//   - service/openai_gateway_upstream_errors.go handleErrorResponse 两行：
//     openAIErrorResponseFailoverHeaders / setOpenAIErrorResponseRetryAfter（本文件）
//
// 不在范围内：Grok 分组的 /v1/images（GrokImages，无流量）、客户端自己发 /v1/responses +
// image_generation 工具（链路 B），它们跟随上游新行为。

const openAIImagesLegacyRetryAfterContextKey = "sub2api.fork.images_legacy_retry_after"

// MarkOpenAIImagesLegacyRetryAfter 由 /v1/images 的 handler 在入口调用：声明本请求的 Retry-After
// 按合并前（v0.2.27 之前）的口径下发。
func MarkOpenAIImagesLegacyRetryAfter(c *gin.Context) {
	if c != nil {
		c.Set(openAIImagesLegacyRetryAfterContextKey, true)
	}
}

// OpenAIImagesLegacyRetryAfter 报告本请求是否带了上面的标记。
func OpenAIImagesLegacyRetryAfter(c *gin.Context) bool {
	if c == nil {
		return false
	}
	marked, _ := c.Get(openAIImagesLegacyRetryAfterContextKey)
	legacy, _ := marked.(bool)
	return legacy
}

// openAIErrorResponseFailoverHeaders 是 handleErrorResponse「账号停调、换号」那一支的
// ResponseHeaders 取值：生图链路上取合并前的 nil（合并前这里不带响应头，换号耗尽时也就不会
// 透传 Retry-After），其余链路与上游相同。
func openAIErrorResponseFailoverHeaders(c *gin.Context, headers http.Header) http.Header {
	if OpenAIImagesLegacyRetryAfter(c) {
		return nil
	}
	return headers.Clone()
}

// setOpenAIErrorResponseRetryAfter 是 handleErrorResponse 写错误响应之前那一行：生图链路上
// 不写（合并前这里没有 Retry-After），其余链路与上游相同。
func setOpenAIErrorResponseRetryAfter(c *gin.Context, statusCode int, headers http.Header, body []byte, cfg *config.Config) {
	if OpenAIImagesLegacyRetryAfter(c) {
		return
	}
	SetUpstreamRateLimitRetryAfter(c, statusCode, headers, body, cfg)
}
