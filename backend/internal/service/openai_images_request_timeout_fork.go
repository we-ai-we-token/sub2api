package service

import (
	"context"
	"net/http"
)

// 二开：OpenAI / Gemini 分组的 /v1/images 链路上，「纯 408」保持 v0.2.24 之前的语义。
//
// 上游 v0.2.24（4480cd90a）把 HTTP 408 加进 shouldFailoverUpstreamError。在此之前，生图链路
// 遇到上游 408 是用户侧错误：只打一次上游、不换号，响应由各出口自己写回；合并后变成按
// gateway.max_account_switches（默认 10）换号整包重放，换号耗尽或组内没有别的号时回
// 502 "Upstream request failed"。
//
// 业务要求（用户明确）：生图的 408 量非常大（生产上占生图记录的八成，几乎全是 adobe 号池的
// "Model is overloaded, please retry later"，每天几十万到上百万次），必须不做任何处理、立刻
// 原样返回给客户。生图链路的既有行为逐字节保持，不存在「顺手改进」。
//
// 做法：不模仿、不事后重建，只让各出口在「纯 408」上做出与合并前相同的那个判断——不进
// failover 分支——之后执行的就是合并前原封未动的那段代码（各出口自己的错误处理：
// handleOpenAIImagesErrorResponse、通用 handleErrorResponse、Gemini 透传的原样回写），
// 响应、日志、ops 事件、账号侧处理、调度上报因此都与合并前相同。
//
// 共享谓词 shouldFailoverUpstreamError / shouldFailoverOpenAIUpstreamResponse 保持与上游
// 逐字节一致（上游用例钉死了它们，非生图链路照常享受 408 换号）。五个出口：
//
//   - 二开自己的四个出口（codex images 端点流式 / 非流式、搬家后的 Responses 链路、Gemini
//     透传）直接调 shouldFailoverOpenAIImagesUpstreamResponse。
//   - 上游自己的 API Key 出口（forwardOpenAIImagesAPIKey）那一行调
//     shouldFailoverOpenAIImagesAPIKeyUpstreamResponse：Images handler 在 ctx 上打了标记
//     （WithOpenAIImagesPlainRequestTimeoutAsUserError）时用二开判定，没有标记时仍用共享
//     谓词——上游用例 TestOpenAIGatewayServiceForwardImages_APIKeyRequestTimeoutReturnsFailoverBeforeWrite
//     直接用 context.Background() 调 ForwardImages，照旧拿到上游语义，不用改它。
//
// 不在范围内：Grok 分组的 /v1/images/*（GrokImages → handleGrokMediaErrorResponse →
// shouldFailoverGrokUpstreamError，未命中 Grok 专属分类时落到共享的 shouldFailoverUpstreamError）。
// 那条出口的纯 408 跟随上游 v0.2.24 起的换号语义（合并前是原样回 408）。它与视频、语音出口共用
// 且目前没有流量；上 Grok 生图之前再评估要不要同样收口。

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

// shouldFailoverOpenAIImagesUpstreamResponse 是二开生图出口用的换号判定，与共享谓词只差两处：
//   - 纯 408 不换号，对 408 的取值等于 v0.2.24 之前共享谓词的取值；
//   - 不走 v0.2.31 的 Claude safeguard 短路与 v0.2.33 的 OpenAI 安全拒绝短路
//     （见 openai_images_claude_safeguard_fork.go）。
func (s *OpenAIGatewayService) shouldFailoverOpenAIImagesUpstreamResponse(account *Account, statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if !s.shouldFailoverOpenAIUpstreamResponse(account, statusCode, upstreamMsg, upstreamBody) &&
		!s.openAIImagesFailoverDespiteSafetyRefusal(account, statusCode, upstreamMsg, upstreamBody) {
		return false
	}
	return !isOpenAIImagesPlainRequestTimeout(statusCode, upstreamMsg, upstreamBody)
}

type openAIImagesPlainRequestTimeoutContextKey struct{}

// WithOpenAIImagesPlainRequestTimeoutAsUserError 由 Images handler 在调用 ForwardImages 时套在
// ctx 上：声明「这次调用按生图链路的既有口径处理纯 408（用户侧错误，不换号）」。
func WithOpenAIImagesPlainRequestTimeoutAsUserError(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIImagesPlainRequestTimeoutContextKey{}, true)
}

// shouldFailoverOpenAIImagesAPIKeyUpstreamResponse 是 forwardOpenAIImagesAPIKey 那一行用的判定：
// ctx 带标记时等同 shouldFailoverOpenAIImagesUpstreamResponse，否则等同共享谓词。
func (s *OpenAIGatewayService) shouldFailoverOpenAIImagesAPIKeyUpstreamResponse(ctx context.Context, account *Account, statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if ctx != nil {
		if marked, _ := ctx.Value(openAIImagesPlainRequestTimeoutContextKey{}).(bool); marked {
			return s.shouldFailoverOpenAIImagesUpstreamResponse(account, statusCode, upstreamMsg, upstreamBody)
		}
	}
	return s.shouldFailoverOpenAIUpstreamResponse(account, statusCode, upstreamMsg, upstreamBody)
}
