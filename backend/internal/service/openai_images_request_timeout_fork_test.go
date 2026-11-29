//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：生图链路上的「纯 408」保持 v0.2.24 之前的语义（openai_images_request_timeout_fork.go）。

const imagesRequestTimeoutForkBody = `{"error":{"message":"Model is overloaded, please retry later","type":"rate_limit_error","code":"overloaded"}}`

const imagesRequestTimeoutForkAccessStateBody = `{"error":{"code":"account_deactivated","message":"Your account has been deactivated."}}`

func imagesRequestTimeoutForkResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusRequestTimeout,
		Header:     http.Header{"Content-Type": {"application/json; charset=utf-8"}, "X-Request-Id": {"req-408"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestIsOpenAIImagesPlainRequestTimeout(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"adobe_overloaded", http.StatusRequestTimeout, imagesRequestTimeoutForkBody, true},
		{"adobe_throttled", http.StatusRequestTimeout, `{"error":{"message":"adobe throttled: status 429 retry-after=none envoy=true","type":"rate_limit_error"}}`, true},
		{"plain_text", http.StatusRequestTimeout, `Request Timeout`, true},
		{"empty_body", http.StatusRequestTimeout, ``, true},
		// v0.2.24 之前就由瞬态处理判据触发换号的 408，仍然换号。
		{"server_overloaded_code", http.StatusRequestTimeout, `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`, false},
		// v0.2.24 之前就由 access-state 判据触发换号的 408，仍然换号。
		{"access_state_code", http.StatusRequestTimeout, imagesRequestTimeoutForkAccessStateBody, false},
		{"other_status", http.StatusBadGateway, imagesRequestTimeoutForkBody, false},
		{"rate_limited", http.StatusTooManyRequests, imagesRequestTimeoutForkBody, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			require.Equal(t, tt.want, isOpenAIImagesPlainRequestTimeout(tt.status, extractUpstreamErrorMessage(body), body))
		})
	}
}

// 二开判定与共享谓词只差「纯 408」这一处：其余状态码、以及按 body 判定的 408 逐一相同。
func TestShouldFailoverOpenAIImagesUpstreamResponse_DiffersOnlyOnPlain408(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	overloaded := []byte(imagesRequestTimeoutForkBody)

	require.True(t, svc.shouldFailoverOpenAIUpstreamResponse(account, http.StatusRequestTimeout, extractUpstreamErrorMessage(overloaded), overloaded),
		"the shared predicate must stay identical to upstream (408 fails over)")
	require.False(t, svc.shouldFailoverOpenAIImagesUpstreamResponse(account, http.StatusRequestTimeout, extractUpstreamErrorMessage(overloaded), overloaded))

	// 硬编码期望（不借二开自己的谓词算）：按 body 判定的 408 在 v0.2.24 之前就换号，必须继续换号。
	for _, raw := range []string{
		imagesRequestTimeoutForkAccessStateBody,
		`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`,
	} {
		body := []byte(raw)
		require.True(t, svc.shouldFailoverOpenAIImagesUpstreamResponse(account, http.StatusRequestTimeout, extractUpstreamErrorMessage(body), body), raw)
	}

	bodies := []string{
		imagesRequestTimeoutForkBody,
		imagesRequestTimeoutForkAccessStateBody,
		`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`,
		`{"error":{"message":"upstream down","type":"upstream_error"}}`,
		`{"error":{"code":"cyber_policy","message":"blocked"}}`,
		`{"error":{"code":"context_length_exceeded","message":"Maximum context length exceeded"}}`,
		`plain text`,
		``,
	}
	for _, status := range []int{400, 401, 402, 403, 404, 405, 408, 413, 422, 429, 500, 502, 503, 529} {
		for _, raw := range bodies {
			body := []byte(raw)
			msg := extractUpstreamErrorMessage(body)
			shared := svc.shouldFailoverOpenAIUpstreamResponse(account, status, msg, body)
			fork := svc.shouldFailoverOpenAIImagesUpstreamResponse(account, status, msg, body)
			if isOpenAIImagesPlainRequestTimeout(status, msg, body) && shared {
				require.False(t, fork, "status=%d body=%q", status, raw)
				continue
			}
			require.Equal(t, shared, fork, "status=%d body=%q", status, raw)
		}
	}
}

// 二开 codex images 端点（裸 context = Group.ImageUseResponsesAPI=false）：纯 408 只打一次上游、
// 不返回 failover。非流式出口回 408 + 上游文案；流式出口走通用错误出口，合并前就是
// 502 "Upstream request failed"，保持原样。
func TestOpenAIImagesRequestTimeoutFork_CodexEndpointKeepsPreMergeBehaviour(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reqBody    string
		wantStatus int
		wantMsg    string
		wantTyped  bool
	}{
		{"non_stream", `{"model":"gpt-image-2","prompt":"draw"}`, http.StatusRequestTimeout, "Model is overloaded, please retry later", true},
		{"stream", `{"model":"gpt-image-2","prompt":"draw","stream":true}`, http.StatusBadGateway, "Upstream request failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.reqBody)
			c, rec := newOpenAIImagesTestContext(t, body)
			require.False(t, groupUsesResponsesImageAPI(c))
			require.Equal(t, AccountTypeOAuth, directImagesTestAccount().Type, "the codex images endpoint only serves OAuth accounts")
			upstream := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)

			result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
			require.Nil(t, result)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.NotErrorAs(t, err, &failoverErr, "a plain 408 must not ask the handler to switch accounts")
			var upErr *OpenAIImagesUpstreamError
			if tc.wantTyped {
				require.ErrorAs(t, err, &upErr)
				require.Equal(t, http.StatusRequestTimeout, upErr.StatusCode)
			} else {
				require.NotErrorAs(t, err, &upErr)
			}
			require.Len(t, upstream.requests, 1)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			require.Equal(t, tc.wantMsg, gjson.Get(rec.Body.String(), "error.message").String(), rec.Body.String())
		})
	}
}

// 搬家后的 Responses 链路（Group.ImageUseResponsesAPI=true 的 OAuth 分组）同样保持合并前口径。
func TestOpenAIImagesRequestTimeoutFork_ResponsesChainKeepsUpstream408(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
	require.True(t, groupUsesResponsesImageAPI(c))
	upstream := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)}
	svc := newOpenAIImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)

	_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.Equal(t, http.StatusRequestTimeout, upErr.StatusCode)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusRequestTimeout, rec.Code, rec.Body.String())
	require.Equal(t, "Model is overloaded, please retry later", gjson.Get(rec.Body.String(), "error.message").String())
}

// Gemini 分组 /v1/images 透传：纯 408 仍是用户侧错误，状态码、body、Content-Type 原样透传。
func TestOpenAIImagesRequestTimeoutFork_GeminiPassthroughKeepsVerbatim408(t *testing.T) {
	const upstreamBody = `{"error":{"message":"image generation timeout, please retry","type":"timeout_error","extra":{"kept":true}}}`
	body := []byte(`{"model":"gemini-nano-banana-2.1","prompt":"draw a cat"}`)
	c, rec := geminiPassthroughTestContext(t, body, "application/json")
	up := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(upstreamBody)}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)

	_, err = svc.ForwardGeminiImagesPassthrough(context.Background(), c, geminiPassthroughAccount(), body, parsed, "gemini-nano-banana-2.1")
	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &upErr, "pre-merge contract: a user-side upstream error, already written verbatim")
	require.Len(t, up.requests, 1)
	require.Equal(t, http.StatusRequestTimeout, rec.Code)
	require.Equal(t, upstreamBody, rec.Body.String())
	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))

	// 对照：5xx 仍然换号。
	c2, rec2 := geminiPassthroughTestContext(t, body, "application/json")
	up2 := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"down"}}`)),
	}}
	svc2 := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up2}
	_, err = svc2.ForwardGeminiImagesPassthrough(context.Background(), c2, geminiPassthroughAccount(), body, parsed, "gemini-nano-banana-2.1")
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.False(t, rec2.Body.Len() > 0, "a failover must leave the response unwritten")
}

// API Key 出口属于上游代码，那一行的判定看 ctx 上的标记：
//   - 没有标记（上游用例就是这样直接调 ForwardImages）：上游语义，纯 408 返回未写响应的 failover；
//   - 有标记（Images handler 的调用）：纯 408 不进 failover 分支，落回合并前的
//     handleOpenAIImagesErrorResponse，返回已写出的用户侧错误。
func TestOpenAIImagesRequestTimeoutFork_APIKeyExitFollowsContextMarker(t *testing.T) {
	reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw"}`)
	run := func(ctx context.Context) (error, *httptest.ResponseRecorder, *httpUpstreamRecorder, *gin.Context) {
		c, rec := newOpenAIImagesTestContext(t, reqBody)
		upstream := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)}
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)
		_, err = svc.ForwardImages(ctx, c, newOpenAIImagesAPIKeyAccount(), reqBody, parsed, "")
		return err, rec, upstream, c
	}

	err, _, upstream, c := run(context.Background())
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr, "without the marker the upstream-owned exit keeps upstream's contract")
	require.False(t, c.Writer.Written())
	require.Len(t, upstream.requests, 1)

	err, rec, upstream, _ := run(WithOpenAIImagesPlainRequestTimeoutAsUserError(context.Background()))
	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.NotErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusRequestTimeout, upErr.StatusCode)
	require.Equal(t, "req-408", upErr.UpstreamRequestID)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusRequestTimeout, rec.Code)
	require.Equal(t, "Model is overloaded, please retry later", gjson.Get(rec.Body.String(), "error.message").String())

	// 标记只影响纯 408：5xx 照旧换号，按 body 判定的 408 照旧换号。
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusBadGateway, `{"error":{"message":"upstream down","type":"upstream_error"}}`},
		{http.StatusRequestTimeout, imagesRequestTimeoutForkAccessStateBody},
		{http.StatusRequestTimeout, `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`},
	} {
		c, _ := newOpenAIImagesTestContext(t, reqBody)
		svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: &http.Response{
			StatusCode: tc.status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(tc.body)),
		}})
		parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
		require.NoError(t, err)
		_, err = svc.ForwardImages(WithOpenAIImagesPlainRequestTimeoutAsUserError(context.Background()), c, newOpenAIImagesAPIKeyAccount(), reqBody, parsed, "")
		require.ErrorAs(t, err, &failoverErr, "status=%d body=%s", tc.status, tc.body)
		require.False(t, c.Writer.Written())
	}
}

func imagesRequestTimeoutForkOpsEvents(c *gin.Context) []OpsUpstreamErrorEvent {
	v, ok := c.Get(OpsUpstreamErrorsKey)
	if !ok {
		return nil
	}
	// 「没有事件」既可能是键不存在，也可能是空切片（见 ops_upstream_context.go 的重置），
	// 读它的地方都只看 len，这里同样不区分。
	var out []OpsUpstreamErrorEvent
	for _, ev := range v.([]*OpsUpstreamErrorEvent) {
		copied := *ev
		copied.AtUnixMs = 0
		out = append(out, copied)
	}
	return out
}

// 带标记时，API Key 出口对纯 408 的全部可观察结果——写给客户端的响应、返回的错误（类型与
// 每个字段）、ops 上游错误事件——都必须与「直接把这个 408 交给合并前的原函数
// handleOpenAIImagesErrorResponse」相同。挂真实的 RateLimitService，账号侧策略（自定义错误码、
// 临时不可调度规则、池模式）由原函数自己裁决；二开没有自己的一套判断。
func TestOpenAIImagesRequestTimeoutFork_APIKeyExitEqualsPreMergeHandler(t *testing.T) {
	passthroughRule := func() *ErrorPassthroughService {
		respCode := http.StatusTeapot
		customMessage := "custom overloaded message"
		ruleSvc := &ErrorPassthroughService{}
		ruleSvc.setLocalCache([]*model.ErrorPassthroughRule{{
			ID: 1, Name: "408-rule", Enabled: true, Priority: 1,
			ErrorCodes: []int{http.StatusRequestTimeout}, Keywords: []string{"overloaded"}, MatchMode: model.MatchModeAll,
			PassthroughCode: false, ResponseCode: &respCode, PassthroughBody: false, CustomMessage: &customMessage,
		}})
		return ruleSvc
	}
	tempRule := map[string]any{
		"temp_unschedulable_enabled": true,
		"temp_unschedulable_rules": []any{map[string]any{
			"error_code": float64(http.StatusRequestTimeout), "keywords": []any{"overloaded"}, "duration_minutes": float64(1),
		}},
	}
	merge := func(maps ...map[string]any) map[string]any {
		out := map[string]any{}
		for _, m := range maps {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	customWithout408 := map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusTooManyRequests)}}
	customWith408 := map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusRequestTimeout)}}
	poolMode := map[string]any{"pool_mode": true}

	bodies := map[string]string{
		"overloaded":   imagesRequestTimeoutForkBody,
		"server_error": `{"error":{"message":"Upstream temporarily unavailable, please retry","type":"server_error"}}`,
		"plain_text":   `Request Timeout`,
	}
	for _, tc := range []struct {
		name       string
		creds      map[string]any
		rule       *ErrorPassthroughService
		body       string
		wantSwitch bool
	}{
		{"production_shape_pool_mode", poolMode, nil, "overloaded", false},
		{"production_shape_server_error", poolMode, nil, "server_error", false},
		{"plain_text_body", poolMode, nil, "plain_text", false},
		{"no_pool_mode", nil, nil, "overloaded", false},
		{"pool_mode_retry_lists_408", merge(poolMode, map[string]any{"pool_mode_retry_status_codes": []any{float64(http.StatusRequestTimeout)}}), nil, "overloaded", false},
		{"custom_codes_without_408", customWithout408, nil, "overloaded", false},
		{"custom_codes_without_408_plus_temp_rule", merge(customWithout408, tempRule), nil, "overloaded", false},
		{"custom_codes_list_408", customWith408, nil, "overloaded", true},
		{"temp_rule", tempRule, nil, "overloaded", true},
		{"pool_mode_plus_temp_rule", merge(poolMode, tempRule), nil, "overloaded", true},
		{"passthrough_rule", poolMode, passthroughRule(), "overloaded", false},
		// 透传规则与账号策略同时命中：合并前透传规则优先，账号侧处理根本不执行。
		{"passthrough_rule_beats_account_policy", customWith408, passthroughRule(), "overloaded", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAccount := func() *Account {
				a := newOpenAIImagesAPIKeyAccount()
				for k, v := range tc.creds {
					a.Credentials[k] = v
				}
				return a
			}
			newSvc := func(up HTTPUpstream) *OpenAIGatewayService {
				svc := newOpenAIImagesTestService(up)
				svc.cfg.Gateway.LogUpstreamErrorBody = true
				svc.rateLimitService = &RateLimitService{accountRepo: &mockAccountRepoForGemini{}}
				return svc
			}
			reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw"}`)
			upstreamBody := bodies[tc.body]

			// 裁判：合并前的原函数。
			wantCtx, wantRec := newOpenAIImagesTestContext(t, reqBody)
			if tc.rule != nil {
				BindErrorPassthroughService(wantCtx, tc.rule)
			}
			_, wantErr := newSvc(&httpUpstreamRecorder{}).handleOpenAIImagesErrorResponse(context.Background(), imagesRequestTimeoutForkResponse(upstreamBody), wantCtx, newAccount(), "gpt-image-1")
			var wantFailover *UpstreamFailoverError
			require.Equal(t, tc.wantSwitch, errors.As(wantErr, &wantFailover), "pre-merge handler decision for this account shape")

			// 现在：经 ForwardImages 走 API Key 出口。
			c, rec := newOpenAIImagesTestContext(t, reqBody)
			if tc.rule != nil {
				BindErrorPassthroughService(c, tc.rule)
			}
			upstream := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(upstreamBody)}
			svc := newSvc(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
			require.NoError(t, err)
			_, gotErr := svc.ForwardImages(WithOpenAIImagesPlainRequestTimeoutAsUserError(context.Background()), c, newAccount(), reqBody, parsed, "")

			require.Len(t, upstream.requests, 1)
			require.Equal(t, wantRec.Code, rec.Code)
			require.Equal(t, wantRec.Body.String(), rec.Body.String(), "client response must be byte-identical")
			require.Equal(t, wantCtx.Writer.Written(), c.Writer.Written())
			require.Equal(t, imagesRequestTimeoutForkOpsEvents(wantCtx), imagesRequestTimeoutForkOpsEvents(c), "ops upstream error events must be identical")

			var gotFailover *UpstreamFailoverError
			if tc.wantSwitch {
				require.ErrorAs(t, gotErr, &gotFailover)
				require.Equal(t, *wantFailover, *gotFailover, "the failover handed to the handler must be identical, response headers included")
				require.Equal(t, "req-408", gotFailover.ResponseHeaders.Get("X-Request-Id"))
				return
			}
			require.NotErrorAs(t, gotErr, &gotFailover)
			wantTyped, ok := wantErr.(*OpenAIImagesUpstreamError)
			require.True(t, ok)
			gotTyped, ok := gotErr.(*OpenAIImagesUpstreamError)
			require.True(t, ok)
			require.Equal(t, *wantTyped, *gotTyped)
		})
	}
}

// stream=true 的请求在排队等槽位时，SSE ping 已按 200 提交了响应头，JSON 错误体写不出去。
// 合并前函数在这种情况下什么都不写、照样返回类型化错误；现在走的是同一个函数，结果相同。
func TestOpenAIImagesRequestTimeoutFork_APIKeyExitAfterSlotWaitPing(t *testing.T) {
	reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw","stream":true}`)
	c, rec := newOpenAIImagesTestContext(t, reqBody)
	c.Header("Content-Type", "text/event-stream")
	_, err := c.Writer.WriteString(":\n\n")
	require.NoError(t, err)

	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)})
	parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
	require.NoError(t, err)
	_, gotErr := svc.ForwardImages(WithOpenAIImagesPlainRequestTimeoutAsUserError(context.Background()), c, newOpenAIImagesAPIKeyAccount(), reqBody, parsed, "")

	var upErr *OpenAIImagesUpstreamError
	require.ErrorAs(t, gotErr, &upErr)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, ":\n\n", rec.Body.String(), "nothing is appended after the ping, exactly as before the merge")
}

// TestOpenAIImagesRequestTimeoutForkHooksPresent 钉住六处 hook 行。
//
// 为什么要读源码：每一处都是把上游的 shouldFailoverOpenAIUpstreamResponse 换成二开判定（或在
// handler 的 ForwardImages 调用上套一层 ctx 标记）。合并冲突若取了上游那一行，编译和其它用例都
// 照常通过，只是生图的 408 又悄悄变回「换十次号、最后回 502」。行为用例覆盖了每个出口，这里
// 再从源码层面兜一道，报错信息直接指向丢失的那一行。
func TestOpenAIImagesRequestTimeoutForkHooksPresent(t *testing.T) {
	forkPredicate := regexp.MustCompile(`s\.shouldFailoverOpenAIImagesUpstreamResponse\(account, resp\.StatusCode, upstreamMsg, respBody\)`)
	for file, want := range map[string]int{
		"openai_images_responses.go":          2, // codex images 端点：非流式 + 流式
		"openai_images_responses_upstream.go": 1, // 搬家后的 Responses 链路
		"gemini_images_passthrough.go":        1, // Gemini 透传
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Len(t, forkPredicate.FindAllString(string(src), -1), want, "%s must use the fork image failover predicate", file)
		require.NotRegexp(t, regexp.MustCompile(`s\.shouldFailoverOpenAIUpstreamResponse\(`), string(src), "%s must not call the shared predicate directly", file)
	}

	apiKeyExit, err := os.ReadFile("openai_images.go")
	require.NoError(t, err)
	require.Regexp(t,
		regexp.MustCompile(`s\.shouldFailoverOpenAIImagesAPIKeyUpstreamResponse\(ctx, account, resp\.StatusCode, upstreamMsg, respBody\)`),
		string(apiKeyExit),
		"openai_images.go: the API-key exit must consult the context marker")
	require.NotRegexp(t, regexp.MustCompile(`s\.shouldFailoverOpenAIUpstreamResponse\(`), string(apiKeyExit),
		"openai_images.go must not call the shared predicate directly")

	handlerSrc, err := os.ReadFile("../handler/openai_images.go")
	require.NoError(t, err)
	require.Regexp(t,
		regexp.MustCompile(`h\.gatewayService\.ForwardImages\(service\.WithOpenAIImagesPlainRequestTimeoutAsUserError\(requestCtx\), c, account, body, parsed, channelMapping\.MappedModel\)`),
		string(handlerSrc),
		"handler/openai_images.go must mark the context it passes to ForwardImages")
}
