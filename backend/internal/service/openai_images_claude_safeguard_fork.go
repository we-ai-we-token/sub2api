package service

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// 二开：/v1/images 链路不走上游 v0.2.31 新加的 Claude safeguard 短路。
//
// 上游（4fd88284d / ffdfdcc80）在共享换号谓词 shouldFailoverOpenAIUpstreamResponse 和通用错误出口
// handleErrorResponse 里加了一层：错误文案是 Anthropic / Bedrock 的内容策略句式（"Output blocked by
// content filtering policy"、"cyber-related safeguards" 等）时不换号、不处理账号，直接把上游文案回给
// 客户端。生图链路合并前遇到这样的 403 / 5xx 是换号，耗尽后回 502 通用文案；按「生图链路既有行为
// 逐字节保持」保留合并前的判断，文本链路跟随上游。
//
// hook 两处：
//   - shouldFailoverOpenAIImagesUpstreamResponse（openai_images_request_timeout_fork.go）：
//     共享谓词返回 false 时，再看是不是被 safeguard 短路的；
//   - handleErrorResponse（只有二开 codex images 端点的流式出口会走到）的 safeguardHit 那一行。

// openAIImagesFailoverDespiteClaudeSafeguard 在共享谓词被 safeguard 短路时，把 v0.2.30 里其余的判断
// 按原顺序重算一遍；没有命中 safeguard 时恒为 false，由共享谓词说了算。
func (s *OpenAIGatewayService) openAIImagesFailoverDespiteClaudeSafeguard(account *Account, statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if !isClaudeSafeguardForAccount(account, statusCode, upstreamBody) {
		return false
	}
	if hit, _, _ := detectOpenAICyberPolicy(upstreamBody); hit {
		return false
	}
	if isOpenAIContextWindowError(upstreamMsg, upstreamBody) {
		return false
	}
	if isOpenAIHTTPUpstreamAccessStateError(statusCode, upstreamMsg, upstreamBody) ||
		isOpenAIRequestBodyTooLargeError(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	if s != nil && s.accountRepo != nil && account != nil && account.IsOpenAICompatible() &&
		statusCode == http.StatusBadRequest && isOpenAICompatibleModelNotFound400(upstreamBody) {
		return true
	}
	return s.shouldFailoverUpstreamError(statusCode) ||
		isOpenAITransientProcessingError(statusCode, upstreamMsg, upstreamBody)
}

// markClaudeSafeguardOutsideOpenAIImages 是 handleErrorResponse 用的：/v1/images 请求恒为 false
// （不打标、走合并前的错误处理），其余链路与上游相同。请求标记由两个生图 handler 在入口打
// （MarkOpenAIImagesLegacyRetryAfter）。
func markClaudeSafeguardOutsideOpenAIImages(c *gin.Context, account *Account, statusCode int, body []byte, models ...string) bool {
	if OpenAIImagesLegacyRetryAfter(c) {
		return false
	}
	return MarkClaudeSafeguardErrorForAccount(c, account, statusCode, body, nil, models...)
}
