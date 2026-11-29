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

// API Key 出口属于上游：它对 408 仍然返回 failover（上游用例钉住），由 handler 侧的
// RestoreOpenAIImagesRequestTimeoutUserError 还原。还原后的客户端响应必须与真正的合并前函数
// handleOpenAIImagesErrorResponse 对同一个上游响应写出的内容逐字节相同。
func TestRestoreOpenAIImagesRequestTimeoutUserError_MatchesPreMergeHandler(t *testing.T) {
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
	for _, tc := range []struct {
		name       string
		mutate     func(*Account)
		rule       *ErrorPassthroughService
		wantStatus int
		wantMsg    string
	}{
		{"plain_account", nil, nil, http.StatusRequestTimeout, "Model is overloaded, please retry later"},
		{"pool_mode_account", func(a *Account) { a.Credentials["pool_mode"] = true }, nil, http.StatusRequestTimeout, "Model is overloaded, please retry later"},
		// 开了自定义错误码但没列 408：合并前就是不带上游细节的 500。
		{"custom_error_codes_without_408", func(a *Account) {
			a.Credentials["custom_error_codes_enabled"] = true
			a.Credentials["custom_error_codes"] = []any{float64(http.StatusTooManyRequests)}
		}, nil, http.StatusInternalServerError, "Upstream gateway error"},
		// 自定义错误码未列 408 时，临时不可调度规则被同一道闸挡住，仍是屏蔽后的 500。
		{"custom_error_codes_without_408_plus_temp_rule", func(a *Account) {
			a.Credentials["custom_error_codes_enabled"] = true
			a.Credentials["custom_error_codes"] = []any{float64(http.StatusTooManyRequests)}
			a.Credentials["temp_unschedulable_enabled"] = true
			a.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
				"error_code": float64(http.StatusRequestTimeout), "keywords": []any{"overloaded"}, "duration_minutes": float64(1),
			}}
		}, nil, http.StatusInternalServerError, "Upstream gateway error"},
		// 把 408 配进池模式同号重试在合并前对生图不生效（纯 408 不进 failover 分支），照样还原。
		{"pool_mode_retry_lists_408", func(a *Account) {
			a.Credentials["pool_mode"] = true
			a.Credentials["pool_mode_retry_status_codes"] = []any{float64(http.StatusRequestTimeout)}
		}, nil, http.StatusRequestTimeout, "Model is overloaded, please retry later"},
		// 管理员配置的错误透传规则优先于一切。
		{"passthrough_rule_wins", nil, passthroughRule(), http.StatusTeapot, "custom overloaded message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newOpenAIImagesAPIKeyAccount()
			if tc.mutate != nil {
				tc.mutate(account)
			}
			reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw"}`)

			// 合并前的真实行为：直接把这个 408 交给 handleOpenAIImagesErrorResponse。
			wantCtx, wantRec := newOpenAIImagesTestContext(t, reqBody)
			if tc.rule != nil {
				BindErrorPassthroughService(wantCtx, tc.rule)
			}
			preMergeSvc := newOpenAIImagesTestService(&httpUpstreamRecorder{})
			_, wantErr := preMergeSvc.handleOpenAIImagesErrorResponse(context.Background(), imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody), wantCtx, account)
			var wantTyped *OpenAIImagesUpstreamError
			require.ErrorAs(t, wantErr, &wantTyped)
			require.Equal(t, tc.wantStatus, wantRec.Code, wantRec.Body.String())
			require.Equal(t, tc.wantMsg, gjson.Get(wantRec.Body.String(), "error.message").String())

			// 现在的行为：上游出口返回 failover，再由二开还原。
			c, rec := newOpenAIImagesTestContext(t, reqBody)
			if tc.rule != nil {
				BindErrorPassthroughService(c, tc.rule)
			}
			upstream := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
			require.NoError(t, err)
			_, forwardErr := svc.ForwardImages(context.Background(), c, account, reqBody, parsed, "")
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, forwardErr, &failoverErr, "the upstream-owned API-key exit keeps upstream's contract")
			require.False(t, c.Writer.Written())

			restored := svc.RestoreOpenAIImagesRequestTimeoutUserError(c, account, forwardErr)
			var gotTyped *OpenAIImagesUpstreamError
			require.ErrorAs(t, restored, &gotTyped)
			require.Equal(t, *wantTyped, *gotTyped, "the handler must get the same typed error the pre-merge function returned, field for field")
			require.Len(t, upstream.requests, 1)
			require.Equal(t, wantRec.Code, rec.Code)
			require.Equal(t, wantRec.Body.String(), rec.Body.String(), "client response must be byte-identical to the pre-merge handler")
		})
	}
}

// 生产上约千分之二的生图 408 带 error.type=server_error（adobe 中转的 "Upstream temporarily
// unavailable" / "temporary image reference failure" / "Image generation timed out"）。它们同样
// 还原：写出的响应、返回给 handler 的类型化错误都与合并前函数相同。handler 会把这种类型判成
// 「可重试」，于是像合并前一样在 408 JSON 后面追加一帧 event: error——那是 handler 层的既有
// 行为，这里不改变它的输入（handler 级用例钉住最终响应体）。
func TestRestoreOpenAIImagesRequestTimeoutUserError_ServerErrorTyped408IsRestored(t *testing.T) {
	for _, upstreamBody := range []string{
		`{"error":{"message":"Upstream temporarily unavailable, please retry","type":"server_error"}}`,
		`{"error":{"message":"temporary image reference failure: fetch image https://static.example.test/a.png: context deadline exceeded","type":"server_error"}}`,
		`{"error":{"message":"Image generation timed out","type":"server_error"}}`,
		`{"error":{"message":"boom","code":"server_error"}}`,
		`{"error":{"message":"An error occurred while processing your request."}}`,
	} {
		t.Run(upstreamBody, func(t *testing.T) {
			account := newOpenAIImagesAPIKeyAccount()
			account.Credentials["pool_mode"] = true
			reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw"}`)

			wantCtx, wantRec := newOpenAIImagesTestContext(t, reqBody)
			_, wantErr := newOpenAIImagesTestService(&httpUpstreamRecorder{}).handleOpenAIImagesErrorResponse(context.Background(), imagesRequestTimeoutForkResponse(upstreamBody), wantCtx, account)
			var wantTyped *OpenAIImagesUpstreamError
			require.ErrorAs(t, wantErr, &wantTyped)
			require.True(t, IsRetryableOpenAIImagesUpstreamError(wantTyped), "premise: the handler treats this typed error as retryable, before and after the merge")

			c, rec := newOpenAIImagesTestContext(t, reqBody)
			upstream := &httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(upstreamBody)}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
			require.NoError(t, err)
			_, forwardErr := svc.ForwardImages(context.Background(), c, account, reqBody, parsed, "")
			restored := svc.RestoreOpenAIImagesRequestTimeoutUserError(c, account, forwardErr)

			gotTyped, ok := restored.(*OpenAIImagesUpstreamError)
			require.True(t, ok, "the handler must receive exactly the type the pre-merge function returned, unwrapped")
			require.Equal(t, *wantTyped, *gotTyped)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, wantRec.Code, rec.Code)
			require.Equal(t, wantRec.Body.String(), rec.Body.String())
		})
	}
}

// 不接管的情形：原样返回上游的 failover，由 handler 按上游语义换号。
func TestRestoreOpenAIImagesRequestTimeoutUserError_LeavesNonPlainCasesAlone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{})
	overloaded := []byte(imagesRequestTimeoutForkBody)
	plain := func() *UpstreamFailoverError {
		return &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: overloaded}
	}
	apiKey := func(mutate func(*Account)) *Account {
		a := newOpenAIImagesAPIKeyAccount()
		if mutate != nil {
			mutate(a)
		}
		return a
	}

	for _, tc := range []struct {
		name    string
		account *Account
		err     error
	}{
		{"not_a_failover", apiKey(nil), io.ErrUnexpectedEOF},
		{"oauth_account", directImagesTestAccount(), plain()},
		{"other_status", apiKey(nil), &UpstreamFailoverError{StatusCode: http.StatusBadGateway, ResponseBody: overloaded}},
		{"credential_failure", apiKey(nil), &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: overloaded, Stage: GatewayFailureStageAccountAuth}},
		{"typed_reason", apiKey(nil), &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: overloaded, Reason: openAIRequestBodyTooLargeReason}},
		{"request_scoped_transient", apiKey(nil), &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: overloaded, RequestScopedTransient: true}},
		{"access_state_body", apiKey(nil), &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: []byte(imagesRequestTimeoutForkAccessStateBody)}},
		// v0.2.24 之前就按 body 判定换号的 408。
		{"server_overloaded_body", apiKey(nil), &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: []byte(`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`)}},
		// 账号对 408 配了显式策略（合并前会停调账号并换号）。
		{"custom_error_codes_list_408", apiKey(func(a *Account) {
			a.Credentials["custom_error_codes_enabled"] = true
			a.Credentials["custom_error_codes"] = []any{float64(http.StatusRequestTimeout)}
		}), plain()},
		{"temp_unschedulable_rule_matches", apiKey(func(a *Account) {
			a.Credentials["temp_unschedulable_enabled"] = true
			a.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
				"error_code": float64(http.StatusRequestTimeout), "keywords": []any{"overloaded"}, "duration_minutes": float64(1),
			}}
		}), plain()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newOpenAIImagesTestContext(t, []byte(`{}`))
			require.Same(t, tc.err, svc.RestoreOpenAIImagesRequestTimeoutUserError(c, tc.account, tc.err))
			require.False(t, c.Writer.Written(), "nothing may be written when the failover is left alone: %s", rec.Body.String())
		})
	}

	c, _ := newOpenAIImagesTestContext(t, []byte(`{}`))
	require.NoError(t, svc.RestoreOpenAIImagesRequestTimeoutUserError(c, apiKey(nil), nil))
}

// ops 上游错误事件要和合并前函数留下的一模一样：拿真正的合并前函数当裁判，逐字段比对
// （时间戳除外）。上游 failover 出口追加的事件 Kind 是 failover、带 UpstreamURL、不带 Detail，
// 还原后必须是合并前的 http_error + Detail、不带 UpstreamURL；透传规则命中时合并前不追加事件。
func TestRestoreOpenAIImagesRequestTimeoutUserError_OpsEventsMatchPreMergeHandler(t *testing.T) {
	respCode := http.StatusTeapot
	customMessage := "custom overloaded message"
	rule := &ErrorPassthroughService{}
	rule.setLocalCache([]*model.ErrorPassthroughRule{{
		ID: 1, Name: "408-rule", Enabled: true, Priority: 1,
		ErrorCodes: []int{http.StatusRequestTimeout}, Keywords: []string{"overloaded"}, MatchMode: model.MatchModeAll,
		PassthroughCode: false, ResponseCode: &respCode, PassthroughBody: false, CustomMessage: &customMessage,
	}})
	events := func(c *gin.Context) []OpsUpstreamErrorEvent {
		v, ok := c.Get(OpsUpstreamErrorsKey)
		if !ok {
			return nil
		}
		// 「没有事件」在上游代码里既可能是键不存在，也可能是空切片（见 ops_upstream_context.go 的
		// 重置），读它的地方都只看 len，这里同样不区分。
		var out []OpsUpstreamErrorEvent
		for _, ev := range v.([]*OpsUpstreamErrorEvent) {
			copied := *ev
			copied.AtUnixMs = 0
			out = append(out, copied)
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		logBody bool
		mutate  func(*Account)
		rule    *ErrorPassthroughService
	}{
		{"plain_account_with_body_logging", true, nil, nil},
		{"plain_account_without_body_logging", false, nil, nil},
		{"custom_error_codes_without_408", true, func(a *Account) {
			a.Credentials["custom_error_codes_enabled"] = true
			a.Credentials["custom_error_codes"] = []any{float64(http.StatusTooManyRequests)}
		}, nil},
		{"passthrough_rule", true, nil, rule},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAccount := func() *Account {
				a := newOpenAIImagesAPIKeyAccount()
				a.Credentials["pool_mode"] = true
				if tc.mutate != nil {
					tc.mutate(a)
				}
				return a
			}
			reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw"}`)

			wantCtx, _ := newOpenAIImagesTestContext(t, reqBody)
			if tc.rule != nil {
				BindErrorPassthroughService(wantCtx, tc.rule)
			}
			preMergeSvc := newOpenAIImagesTestService(&httpUpstreamRecorder{})
			preMergeSvc.cfg.Gateway.LogUpstreamErrorBody = tc.logBody
			_, _ = preMergeSvc.handleOpenAIImagesErrorResponse(context.Background(), imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody), wantCtx, newAccount())

			c, _ := newOpenAIImagesTestContext(t, reqBody)
			if tc.rule != nil {
				BindErrorPassthroughService(c, tc.rule)
			}
			svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)})
			svc.cfg.Gateway.LogUpstreamErrorBody = tc.logBody
			account := newAccount()
			parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
			require.NoError(t, err)
			_, forwardErr := svc.ForwardImages(context.Background(), c, account, reqBody, parsed, "")
			_ = svc.RestoreOpenAIImagesRequestTimeoutUserError(c, account, forwardErr)

			require.Equal(t, events(wantCtx), events(c))
		})
	}

	// 更早的一次真实换号（别的账号）留下的事件不受影响。
	account := newOpenAIImagesAPIKeyAccount()
	c, _ := newOpenAIImagesTestContext(t, []byte(`{}`))
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: 7, UpstreamStatusCode: http.StatusBadGateway, Kind: "failover", UpstreamURL: "https://other.test/v1/images/generations"})
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: account.ID, UpstreamStatusCode: http.StatusRequestTimeout, Kind: "failover"})
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{})
	_ = svc.RestoreOpenAIImagesRequestTimeoutUserError(c, account, &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: []byte(imagesRequestTimeoutForkBody)})
	got := events(c)
	require.Len(t, got, 2)
	require.Equal(t, "failover", got[0].Kind)
	require.Equal(t, "https://other.test/v1/images/generations", got[0].UpstreamURL)
	require.Equal(t, "http_error", got[1].Kind)
}

// stream=true 的请求在排队等槽位时，SSE ping 已按 200 提交了响应头，JSON 错误体写不出去。
// 合并前函数在这种情况下什么都不写、照样返回类型化错误；这里必须一样（不补任何东西）。
func TestRestoreOpenAIImagesRequestTimeoutUserError_HeadersCommittedBySlotWaitPing(t *testing.T) {
	account := newOpenAIImagesAPIKeyAccount()
	ping := func() (*gin.Context, *httptest.ResponseRecorder) {
		c, rec := newOpenAIImagesTestContext(t, []byte(`{}`))
		c.Header("Content-Type", "text/event-stream")
		_, err := c.Writer.WriteString(":\n\n")
		require.NoError(t, err)
		return c, rec
	}

	wantCtx, wantRec := ping()
	_, wantErr := newOpenAIImagesTestService(&httpUpstreamRecorder{}).handleOpenAIImagesErrorResponse(context.Background(), imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody), wantCtx, account)
	var wantTyped *OpenAIImagesUpstreamError
	require.ErrorAs(t, wantErr, &wantTyped)

	c, rec := ping()
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{})
	restored := svc.RestoreOpenAIImagesRequestTimeoutUserError(c, account, &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: []byte(imagesRequestTimeoutForkBody)})

	gotTyped, ok := restored.(*OpenAIImagesUpstreamError)
	require.True(t, ok)
	require.Equal(t, wantTyped.StatusCode, gotTyped.StatusCode)
	require.Equal(t, wantTyped.Message, gotTyped.Message)
	require.Equal(t, wantRec.Code, rec.Code)
	require.Equal(t, wantRec.Body.String(), rec.Body.String())
	require.Equal(t, ":\n\n", rec.Body.String(), "nothing is appended after the ping, exactly as before the merge")
}

// 「账号对 408 配了显式策略」的判定必须与真实的账号侧处理一致：挂上真正的 RateLimitService，
// 让合并前函数 handleOpenAIImagesErrorResponse 自己决定换不换号，再看二开的还原是否做了同样的
// 选择、写了同样的响应。前面几条用例的 rateLimitService 都是 nil，证明不了这一点。
func TestRestoreOpenAIImagesRequestTimeoutUserError_AccountPolicyAgreesWithPreMergeHandler(t *testing.T) {
	tempRule := func(extra map[string]any) map[string]any {
		creds := map[string]any{
			"temp_unschedulable_enabled": true,
			"temp_unschedulable_rules": []any{map[string]any{
				"error_code": float64(http.StatusRequestTimeout), "keywords": []any{"overloaded"}, "duration_minutes": float64(1),
			}},
		}
		for k, v := range extra {
			creds[k] = v
		}
		return creds
	}
	newSvc := func(up HTTPUpstream) *OpenAIGatewayService {
		svc := newOpenAIImagesTestService(up)
		svc.rateLimitService = &RateLimitService{accountRepo: &mockAccountRepoForGemini{}}
		return svc
	}
	for _, tc := range []struct {
		name       string
		creds      map[string]any
		wantSwitch bool
	}{
		{"no_policy", nil, false},
		{"pool_mode_no_policy", map[string]any{"pool_mode": true}, false},
		{"custom_codes_list_408", map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusRequestTimeout)}}, true},
		{"custom_codes_without_408", map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusTooManyRequests)}}, false},
		{"temp_rule", tempRule(nil), true},
		{"custom_codes_without_408_plus_temp_rule", tempRule(map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusTooManyRequests)}}), false},
		{"pool_mode_plus_temp_rule", tempRule(map[string]any{"pool_mode": true}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAccount := func() *Account {
				a := newOpenAIImagesAPIKeyAccount()
				for k, v := range tc.creds {
					a.Credentials[k] = v
				}
				return a
			}
			reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw"}`)

			// 裁判：合并前的真实函数。
			wantCtx, wantRec := newOpenAIImagesTestContext(t, reqBody)
			_, wantErr := newSvc(&httpUpstreamRecorder{}).handleOpenAIImagesErrorResponse(context.Background(), imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody), wantCtx, newAccount(), "gpt-image-1")
			var wantFailover *UpstreamFailoverError
			preMergeSwitched := errors.As(wantErr, &wantFailover)
			require.Equal(t, tc.wantSwitch, preMergeSwitched, "pre-merge handler decision for this account shape")

			// 现在：上游出口 + 二开还原。
			c, rec := newOpenAIImagesTestContext(t, reqBody)
			svc := newSvc(&httpUpstreamRecorder{resp: imagesRequestTimeoutForkResponse(imagesRequestTimeoutForkBody)})
			account := newAccount()
			parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
			require.NoError(t, err)
			_, forwardErr := svc.ForwardImages(context.Background(), c, account, reqBody, parsed, "")
			restored := svc.RestoreOpenAIImagesRequestTimeoutUserError(c, account, forwardErr)
			var gotFailover *UpstreamFailoverError
			require.Equal(t, preMergeSwitched, errors.As(restored, &gotFailover), "the restore must switch accounts exactly when the pre-merge handler did")
			if preMergeSwitched {
				require.False(t, c.Writer.Written(), "a failover must leave the response unwritten")
				return
			}
			require.Equal(t, wantRec.Code, rec.Code)
			require.Equal(t, wantRec.Body.String(), rec.Body.String())
		})
	}
}

// TestOpenAIImagesRequestTimeoutForkHooksPresent 钉住五处 hook。
//
// 为什么要读源码：四个二开出口的 hook 都是把上游的 shouldFailoverOpenAIUpstreamResponse 换成
// 二开判定，handler 的 hook 是在 ForwardImages 返回值上套一层。合并冲突若取了上游那一行，编译和
// 其它用例都照常通过，只是生图的 408 又悄悄变回「换十次号、最后回 502」。行为用例覆盖了每个
// 出口，这里再从源码层面兜一道，报错信息直接指向丢失的那一行。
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

	handlerSrc, err := os.ReadFile("../handler/openai_images.go")
	require.NoError(t, err)
	require.Regexp(t,
		regexp.MustCompile(`h\.gatewayService\.RestoreOpenAIImagesRequestTimeoutUserError\(c, account, err\)`),
		string(handlerSrc),
		"handler/openai_images.go must restore the plain-408 failover from the upstream API-key exit")
}

func TestOpenAIImagesRequestTimeoutFork_RestoreNeedsContext(t *testing.T) {
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{})
	failover := &UpstreamFailoverError{StatusCode: http.StatusRequestTimeout, ResponseBody: []byte(imagesRequestTimeoutForkBody)}
	require.Same(t, error(failover), svc.RestoreOpenAIImagesRequestTimeoutUserError(nil, newOpenAIImagesAPIKeyAccount(), failover))

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	require.Same(t, error(failover), svc.RestoreOpenAIImagesRequestTimeoutUserError(c, nil, failover))
}
