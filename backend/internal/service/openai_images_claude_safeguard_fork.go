package service

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// 二开：/v1/images 链路不走上游新加的两条「内容安全拒绝」短路。
//
//   - Claude safeguard（v0.2.31，4fd88284d / ffdfdcc80）：错误文案是 Anthropic / Bedrock 的内容策略句式
//     （"Output blocked by content filtering policy"、"cyber-related safeguards" 等）。
//   - OpenAI 安全拒绝（v0.2.33，3b3d5e74b，判定词由 42b73f4fb 扩充）：isOpenAIUpstreamSafetyRefusal 命中，
//     即 moderation_blocked / content_policy_violation / content_filter / invalid_prompt 等 code、
//     {"type":"error"} 信封里的安全文案，以及任意状态码下 incomplete_details / choices 里的安全标记。
//
// 上游在共享换号谓词 shouldFailoverOpenAIUpstreamResponse 和通用错误出口 handleErrorResponse 里各加了一层：
// 命中时不换号、不处理账号，直接把上游错误回给客户端。生图链路合并前没有这一层：403 / 429 / 5xx 照常处理
// 账号并换号（池模式号先同号重试），耗尽后回 502 通用文案；codex images 端点流式出口上的 400 命中账号的
// 临时停调规则时写冷却并换号。按「生图链路既有行为逐字节保持」保留合并前的判断，文本链路跟随上游。
//
// hook 三处：
//   - shouldFailoverOpenAIImagesUpstreamResponse（openai_images_request_timeout_fork.go）：
//     共享谓词返回 false 时，再看是不是被这两条短路的；
//   - handleErrorResponse（只有二开 codex images 端点的流式出口会走到）的 safeguardHit 那一行；
//   - 同一个函数里紧接着的 openAISafetyHit 那一行。
//
// 想让生图跟随上游：删掉 openAIImagesFailoverDespiteSafetyRefusal 的调用，并把后两行换回
// MarkClaudeSafeguardErrorForAccount(c, account, resp.StatusCode, body, nil, markModels...) 和
// MarkOpenAIUpstreamSafetyEvent(c, resp.StatusCode, body, resp.Header.Get("x-request-id"))。

// openAIImagesFailoverDespiteSafetyRefusal 在共享谓词被上面两条短路时，把 v0.2.30 里其余的判断
// 按原顺序重算一遍；两条都没命中时恒为 false，由共享谓词说了算。
func (s *OpenAIGatewayService) openAIImagesFailoverDespiteSafetyRefusal(account *Account, statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if !isClaudeSafeguardForAccount(account, statusCode, upstreamBody) &&
		!isOpenAIUpstreamSafetyRefusal(statusCode, upstreamBody) {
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

// markOpenAISafetyOutsideOpenAIImages 同上，用在 openAISafetyHit 那一行：标记照打（合并前就打，供 ops 与
// 风控读取），但 /v1/images 请求恒返回 false，之后照合并前处理账号；其余链路与上游相同。
func markOpenAISafetyOutsideOpenAIImages(c *gin.Context, statusCode int, body []byte, upstreamRequestID string) bool {
	return MarkOpenAIUpstreamSafetyEvent(c, statusCode, body, upstreamRequestID) && !OpenAIImagesLegacyRetryAfter(c)
}
