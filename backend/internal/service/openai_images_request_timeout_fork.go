package service

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
)

// 二开：OpenAI / Gemini 分组的 /v1/images 链路上，「纯 408」保持 v0.2.24 之前的语义。
//
// 上游 v0.2.24（4480cd90a）把 HTTP 408 加进 shouldFailoverUpstreamError。在此之前，生图链路
// 遇到上游 408 是用户侧错误：只打一次上游、不换号，响应由各出口自己写回；合并后变成按
// gateway.max_account_switches（默认 10）换号整包重放，换号耗尽或组内没有别的号时回
// 502 "Upstream request failed"。
//
// 对这个部署两头都不合适：生图的 408 几乎全部来自中转整体过载（adobe 号池的
// "Model is overloaded, please retry later"，生产上占生图记录的八成、每天上百万次，而且都在
// 单账号分组里），换号只是把 10–30MB 的请求体再发一遍、把故障放大；客户端又一直按
// 「408 + 上游文案」做重试判断，静默换成 502 + 通用文案是对外契约变化。
//
// 共享谓词 shouldFailoverUpstreamError / shouldFailoverOpenAIUpstreamResponse 保持与上游
// 逐字节一致（上游用例钉死了它们，非生图链路照常享受 408 换号）。二开只在生图链路收口：
//
//   - 二开自己的四个出口（codex images 端点流式 / 非流式、搬家后的 Responses 链路、Gemini
//     透传）改调 shouldFailoverOpenAIImagesUpstreamResponse：纯 408 不进 failover 分支，
//     原样落回各出口合并前的错误处理。
//   - 上游自己的 API Key 出口（forwardOpenAIImagesAPIKey，上游用例断言它对 408 返回
//     failover）不动；由 Images handler 在拿到转发错误后调
//     RestoreOpenAIImagesRequestTimeoutUserError，把它还原成合并前的用户侧错误。
//
// 不在范围内：Grok 分组的 /v1/images/*（GrokImages → handleGrokMediaErrorResponse →
// shouldFailoverGrokUpstreamError，未命中 Grok 专属分类时落到共享的 shouldFailoverUpstreamError）。
// 那条出口的纯 408 跟随上游 v0.2.24 起的换号语义（合并前是原样回 408）。它与视频、语音出口共用
// 且目前没有流量，上面的理由对它不成立；上 Grok 生图之前再评估要不要同样收口。
//
// 各出口合并前对纯 408 的客户端响应并不相同，这里逐一保持原样，不做统一：
//
//	API Key 原生 / codex 端点非流式 / Responses 链路：handleOpenAIImagesErrorResponse，
//	    即 408 + 上游 type / message / code（错误透传规则优先；账号开了自定义错误码且未列
//	    408 时是不带上游细节的 500 "Upstream gateway error"）
//	codex 端点流式：通用 handleErrorResponse，即 502 "Upstream request failed"
//	Gemini 透传：状态码与 body 原样透传

// isOpenAIImagesPlainRequestTimeout 判断一次上游错误是不是「仅仅因为状态码是 408」才被共享
// 谓词判成可换号。access-state、请求体过大、瞬态处理这三类按 body 判定的情形在 v0.2.24
// 之前就会换号，不算在内。
func isOpenAIImagesPlainRequestTimeout(statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if statusCode != http.StatusRequestTimeout {
		return false
	}
	return !isOpenAIHTTPUpstreamAccessStateError(statusCode, upstreamMsg, upstreamBody) &&
		!isOpenAIRequestBodyTooLargeError(statusCode, upstreamMsg, upstreamBody) &&
		!isOpenAITransientProcessingError(statusCode, upstreamMsg, upstreamBody)
}

// shouldFailoverOpenAIImagesUpstreamResponse 是二开生图出口用的换号判定：与共享谓词只差一处——
// 纯 408 不换号。
func (s *OpenAIGatewayService) shouldFailoverOpenAIImagesUpstreamResponse(account *Account, statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if !s.shouldFailoverOpenAIUpstreamResponse(account, statusCode, upstreamMsg, upstreamBody) {
		return false
	}
	return !isOpenAIImagesPlainRequestTimeout(statusCode, upstreamMsg, upstreamBody)
}

// openAIImagesAccountPolicyCoversStatus 判断账号侧处理在 v0.2.24 之前是否会因这个状态码停调账号并
// 换号（handleOpenAIImagesErrorResponse 里的 shouldDisable 二级 failover）：自定义错误码开启且
// 覆盖了它，或未开自定义错误码时临时不可调度规则命中。
//
// 自定义错误码已开启但没列该状态码时不算：合并前在进入账号侧处理之前就被屏蔽成 500，临时不可
// 调度规则也被同一道闸挡住（HandleTempUnschedulable / HandleUpstreamError 都先看
// ShouldHandleErrorCode），规则写了也不生效。
func openAIImagesAccountPolicyCoversStatus(account *Account, statusCode int, body []byte) bool {
	if account == nil {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) {
		return false
	}
	if account.IsCustomErrorCodesEnabled() {
		return true
	}
	return len(matchTempUnschedulableRules(account, statusCode, body)) > 0
}

// isOpenAIImagesAPIKeyPlainRequestTimeoutFailover 识别 forwardOpenAIImagesAPIKey 因纯 408
// 返回的 failover：只认 API Key 账号（这个出口只服务它），并排除一切在 v0.2.24 之前就会
// 换号的情形。
func isOpenAIImagesAPIKeyPlainRequestTimeoutFailover(account *Account, failoverErr *UpstreamFailoverError) bool {
	if account == nil || failoverErr == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	if failoverErr.StatusCode != http.StatusRequestTimeout {
		return false
	}
	// 带 Reason / Stage 的是凭证、请求体过大等类型化 failover；RequestScopedTransient 是容量降载。
	// RetryableOnSameAccount（账号把 408 配进了 pool_mode_retry_status_codes）照样接管：合并前
	// 纯 408 根本不进 failover 分支，池模式同号重试对生图的 408 从未生效过，四个二开出口也是
	// 同样口径（纯 408 在算 RetryableOnSameAccount 之前就已经判成不换号）。
	if failoverErr.Reason != "" || failoverErr.Stage != "" || failoverErr.RequestScopedTransient {
		return false
	}
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(failoverErr.ResponseBody)))
	if !isOpenAIImagesPlainRequestTimeout(failoverErr.StatusCode, upstreamMsg, failoverErr.ResponseBody) {
		return false
	}
	return !openAIImagesAccountPolicyCoversStatus(account, failoverErr.StatusCode, failoverErr.ResponseBody)
}

// RestoreOpenAIImagesRequestTimeoutUserError 由 Images handler 在 ForwardImages 返回后调用。
//
// err 是 API Key 出口因纯 408 返回的 failover 时，做合并前 handleOpenAIImagesErrorResponse 对
// 这个响应做的事，并返回它当时返回的那个 *OpenAIImagesUpstreamError；handler 拿到的输入与合并前
// 相同，后面怎么走也就与合并前相同。其余任何情况原样返回 err。
//
// 原则：生图链路的既有行为逐字节保持，这里不做任何「顺手改进」。具体包括：
//   - 写回的三步与合并前同序：错误透传规则 → 自定义错误码未列该状态码时屏蔽成 500 → 上游真实的
//     状态码与 type / message / code / param；ops 上游错误事件、错误体日志按合并前的样子补齐。
//   - 上游 error.type 为 server_error 的 408（生产上 adobe 中转的 "Upstream temporarily
//     unavailable" / "temporary image reference failure" / "Image generation timed out"，约占
//     生图 408 的千分之二）：合并前 handler 把这种类型化错误判成可重试，因为响应已经写出而不
//     换号，改为在 408 JSON 后面再追加一帧 `event: error`。客户端一直收到的就是这个响应体，
//     照旧，不要「清理」。
//   - stream=true 的请求若在排队等槽位时已被 SSE ping 提交了响应头，JSON 写不出去；合并前
//     照样返回类型化错误（写没写成不看），这里也一样。
//
// 账号侧的副作用（handleOpenAIAccountUpstreamError）上游的 failover 出口已经执行过，这里不再
// 重复；对没有给 408 配显式策略的账号它本来就不改任何状态。
func (s *OpenAIGatewayService) RestoreOpenAIImagesRequestTimeoutUserError(c *gin.Context, account *Account, err error) error {
	var failoverErr *UpstreamFailoverError
	if err == nil || c == nil || !errors.As(err, &failoverErr) {
		return err
	}
	if !isOpenAIImagesAPIKeyPlainRequestTimeoutFailover(account, failoverErr) {
		return err
	}

	body := failoverErr.ResponseBody
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	upstreamDetail := ""
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, failoverErr.StatusCode, upstreamMsg, upstreamDetail)
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.openai_gateway",
			"OpenAI images upstream error %d (account=%d platform=%s type=%s): %s",
			failoverErr.StatusCode,
			account.ID,
			account.Platform,
			account.Type,
			truncateForLog(body, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes),
		)
	}

	// 错误透传规则命中：合并前在这里直接写回，不追加 ops 上游错误事件。
	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c,
		account.Platform,
		failoverErr.StatusCode,
		body,
		http.StatusBadGateway,
		"upstream_error",
		"Upstream request failed",
	); matched {
		upstreamRequestID := restoreOpenAIImagesRequestTimeoutOpsEvent(c, account, failoverErr, upstreamDetail, false)
		upErr := &OpenAIImagesUpstreamError{StatusCode: status, ErrorType: errType, Message: errMsg, UpstreamRequestID: upstreamRequestID}
		writeOpenAIImagesUpstreamErrorResponse(c, upErr)
		return upErr
	}

	upstreamRequestID := restoreOpenAIImagesRequestTimeoutOpsEvent(c, account, failoverErr, upstreamDetail, true)
	var upErr *OpenAIImagesUpstreamError
	if !account.ShouldHandleErrorCode(failoverErr.StatusCode) {
		upErr = &OpenAIImagesUpstreamError{
			StatusCode:        http.StatusInternalServerError,
			ErrorType:         "upstream_error",
			Message:           "Upstream gateway error",
			UpstreamRequestID: upstreamRequestID,
		}
	} else {
		upErr = openAIImagesUpstreamErrorFromHTTP(failoverErr.StatusCode, failoverErr.ResponseHeaders, body)
		upErr.UpstreamRequestID = upstreamRequestID
	}
	writeOpenAIImagesUpstreamErrorResponse(c, upErr)
	return upErr
}

// restoreOpenAIImagesRequestTimeoutOpsEvent 把上游 failover 出口刚追加的那条 ops 上游错误事件
// 改回合并前的样子，并返回上游的 x-request-id（failover 错误本身不带响应头，这是唯一还留着它
// 的地方；合并前的类型化错误带着它）。
//
// keep=true：Kind 是 "http_error"（这次请求并没有换号）、带上游错误体 Detail、不带
// UpstreamURL——与 handleOpenAIImagesErrorResponse 追加的事件字段一致。keep=false：合并前这个
// 分支（错误透传规则命中）不追加事件，把它拿掉。
func restoreOpenAIImagesRequestTimeoutOpsEvent(c *gin.Context, account *Account, failoverErr *UpstreamFailoverError, upstreamDetail string, keep bool) string {
	upstreamRequestID := ""
	if failoverErr != nil && failoverErr.ResponseHeaders != nil {
		upstreamRequestID = strings.TrimSpace(failoverErr.ResponseHeaders.Get("x-request-id"))
	}
	if c == nil || account == nil || failoverErr == nil {
		return upstreamRequestID
	}
	v, ok := c.Get(OpsUpstreamErrorsKey)
	if !ok {
		return upstreamRequestID
	}
	events, ok := v.([]*OpsUpstreamErrorEvent)
	if !ok || len(events) == 0 {
		return upstreamRequestID
	}
	last := events[len(events)-1]
	if last == nil || last.Kind != "failover" || last.AccountID != account.ID || last.UpstreamStatusCode != failoverErr.StatusCode {
		return upstreamRequestID
	}
	if upstreamRequestID == "" {
		upstreamRequestID = strings.TrimSpace(last.UpstreamRequestID)
	}
	if !keep {
		c.Set(OpsUpstreamErrorsKey, events[:len(events)-1])
		return upstreamRequestID
	}
	last.Kind = "http_error"
	last.Detail = strings.TrimSpace(upstreamDetail)
	last.UpstreamURL = ""
	return upstreamRequestID
}
