package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 二开：OpenAI 分组 /v1/images 上 429 的同号重试与兜底冷却保持合并前。
//
// 上游 v0.2.33 改了两处共享的 429 处理：
//
//   - 7320e7b70：classifyOpenAIOAuth429 新增 openAIOAuth429UsageLimit，即错误 code / type 是
//     usage_limit_reached、但没带重置时间的 429。合并前这种 429 算瞬时 429：OAuth 号先同号重试（每 500ms
//     一次、最多 2 分钟），窗口用完才写冷却并换号；合并后第一次就写冷却并换号。客户端耗时、打上游的
//     次数、账号冷却都会变，组内账号全部耗尽后，下一个请求还会从 429 变成 503。带重置时间的
//     usage_limit_reached 走更前面的分支，前后一致。
//   - 11b246609：429 兜底冷却从 SetRateLimited 改成 SetRateLimitedIfLater，账号已有更长的冷却时不再覆盖。
//
// 按「生图链路既有行为逐字节保持」（包括账号状态写入），带上游自己的 /v1/images 入站标记
// （handler/openai_images.go 的 WithOpenAIImagesEndpoint）的请求保持合并前口径，其余链路跟随上游。
//
// hook 四处：
//   - openai_account_runtime_block_fastpath.go markOpenAIOAuth429RateLimited 里分类的那一行；
//   - ratelimit_service.go handle429 里调 ShouldRetryOpenAIOAuth429 的那一行；
//   - openai_images_responses_upstream.go 上游 4xx 段构造换号错误的那一处（Responses 桥与直调）；
//   - ratelimit_service.go apply429FallbackRateLimit 里选 SetRateLimitedIfLater 的那一行。
//
// 生图里另外几处 newOpenAIAccountFailoverError 不用改：流内错误只有状态码 >= 500 才会走到，
// handleOpenAIImagesErrorResponse 只处理已判定不换号的错误；codex images 端点两个出口自己构造换号错误，
// 本来就不同号重试，只受前两处影响。
//
// 想让生图跟随上游：前两处把实参换回 responseBody，第三处换回 newOpenAIAccountFailoverError，
// 第四处删掉 && !OpenAIImagesEndpointFromContext(ctx)。

// openAIImagesLegacyOAuth429Body 返回给 classifyOpenAIOAuth429 看的响应体：/v1/images 请求命中上游新加的
// openAIOAuth429UsageLimit 时，把 usage_limit_reached 换成分类器不认的写法，分类落回合并前的瞬时 429；
// 其余情况原样返回。只用于分类，不下发给客户端。
func openAIImagesLegacyOAuth429Body(ctx context.Context, headers http.Header, body []byte) []byte {
	if !OpenAIImagesEndpointFromContext(ctx) {
		return body
	}
	if disposition, _ := classifyOpenAIOAuth429(headers, body); disposition != openAIOAuth429UsageLimit {
		return body
	}
	for _, path := range []string{"response.error.code", "response.error.type", "error.code", "error.type"} {
		if !strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, path).String()), "usage_limit_reached") {
			continue
		}
		if neutral, err := sjson.SetBytes(body, path, "usage_limit"); err == nil {
			body = neutral
		}
	}
	return body
}

// newOpenAIImagesAccountFailoverError 等同 newOpenAIAccountFailoverError，只是分类时用上面的响应体，让
// /v1/images 请求拿到合并前的同号重试窗口；错误里带的仍是上游原始响应体。
func (s *OpenAIGatewayService) newOpenAIImagesAccountFailoverError(
	ctx context.Context,
	account *Account,
	statusCode int,
	headers http.Header,
	body []byte,
	upstreamMsg string,
	shouldDisable bool,
	retryableOnSameAccount bool,
) *UpstreamFailoverError {
	failoverErr := s.newOpenAIAccountFailoverError(account, statusCode, headers, openAIImagesLegacyOAuth429Body(ctx, headers, body), upstreamMsg, shouldDisable, retryableOnSameAccount)
	failoverErr.ResponseBody = body
	return failoverErr
}
