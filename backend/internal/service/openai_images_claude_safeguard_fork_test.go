//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// v0230ShouldFailoverOpenAIUpstreamResponse 是 v0.2.30 共享换号谓词的副本，当裁判用：与现在的上游版本
// 只差开头那两条短路（v0.2.31 的 Claude safeguard、v0.2.33 的 OpenAI 安全拒绝）。
func v0230ShouldFailoverOpenAIUpstreamResponse(s *OpenAIGatewayService, account *Account, statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if hit, _, _ := detectOpenAICyberPolicy(upstreamBody); hit {
		return false
	}
	if isOpenAIContextWindowError(upstreamMsg, upstreamBody) {
		return false
	}
	if isOpenAIHTTPUpstreamAccessStateError(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	if isOpenAIRequestBodyTooLargeError(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	if s != nil && s.accountRepo != nil && account != nil && account.IsOpenAICompatible() && statusCode == http.StatusBadRequest &&
		isOpenAICompatibleModelNotFound400(upstreamBody) {
		return true
	}
	if s.shouldFailoverUpstreamError(statusCode) {
		return true
	}
	return isOpenAITransientProcessingError(statusCode, upstreamMsg, upstreamBody)
}

func TestOpenAIImagesClaudeSafeguardForkPredicateMatchesPreMerge(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: openAIImagesRetryAfterForkRepo{}}
	accounts := map[string]*Account{
		"openai_apikey": {ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		"openai_oauth":  {ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
		"gemini_apikey": {ID: 3, Platform: PlatformGemini, Type: AccountTypeAPIKey},
	}
	bodies := []string{
		`{"error":{"type":"invalid_request_error","message":"Output blocked by content filtering policy"}}`,
		`{"error":{"message":"This request triggered cyber-related safeguards. See claude.com/form/cyber-use-case"}}`,
		`{"error":{"message":"Violates Anthropic's Usage Policy","code":"model_not_found"}}`,
		`{"error":{"message":"Output blocked by content filtering policy: your input exceeds the context window of this model","code":"context_length_exceeded"}}`,
		`{"error":{"message":"Output blocked by content filtering policy","code":"cyber_policy"}}`,
		`{"error":{"message":"Your request was rejected by our safety systems.","code":"content_policy_violation"}}`,
		`{"error":{"message":"Your request was rejected by the safety system.","type":"image_generation_user_error","code":"moderation_blocked"}}`,
		`{"error":{"message":"Your task failed as a result of our safety system.","code":"contentFilter","type":"image_generation_user_error"}}`,
		`{"error":{"message":"Your prompt was flagged as potentially violating our usage policy.","code":"invalid_prompt"}}`,
		`{"error":{"message":"declined","type":"invalid_request_error","code":"refusal"}}`,
		`{"type":"error","error":{"type":"permission_error","message":"This request violates our Usage Policy"}}`,
		`{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"error":{"message":"filtered","type":"server_error"}}`,
		`{"error":{"message":"filtered","type":"server_error"},"choices":[{"finish_reason":"content_filter"}]}`,
		`{"error":{"message":"filtered","type":"server_error"},"choices":[{"message":{"refusal":"I can't"}}]}`,
		`{"error":{"message":"Your input exceeds the context window of this model","code":"moderation_blocked"}}`,
		`{"error":{"message":"Your account has been deactivated.","code":"account_deactivated"},"choices":[{"finish_reason":"content_filter"}]}`,
		`{"error":{"type":"server_error","message":"Upstream temporarily unavailable"}}`,
		`{"error":{"message":"bad request","type":"invalid_request_error"}}`,
	}
	claudeShortCircuited, openAIShortCircuited := 0, 0
	for name, account := range accounts {
		for _, raw := range bodies {
			for _, status := range []int{400, 401, 402, 403, 404, 408, 409, 413, 422, 429, 500, 502, 503, 504, 529} {
				body := []byte(raw)
				msg := extractUpstreamErrorMessage(body)
				want := v0230ShouldFailoverOpenAIUpstreamResponse(svc, account, status, msg, body) &&
					!isOpenAIImagesPlainRequestTimeout(status, msg, body)
				label := fmt.Sprintf("%s %d %s", name, status, raw)
				require.Equal(t, want, svc.shouldFailoverOpenAIImagesUpstreamResponse(account, status, msg, body), label)
				if want && !svc.shouldFailoverOpenAIUpstreamResponse(account, status, msg, body) {
					if isClaudeSafeguardForAccount(account, status, body) {
						claudeShortCircuited++
					} else {
						openAIShortCircuited++
					}
				}
			}
		}
	}
	require.Positive(t, claudeShortCircuited, "上游的 Claude safeguard 短路已不存在时，hook 里对应的条件可以删掉")
	require.Positive(t, openAIShortCircuited, "上游的 OpenAI 安全拒绝短路已不存在时，hook 里对应的条件可以删掉")
}

// 上游 v0.2.33 把 OpenAI 自己的安全拒绝也判成不换号。五个出口合并前都照常换号：返回带原始响应体的
// UpstreamFailoverError、不写响应（期望值在合并前的提交 backup/release-before-v0.2.33 上实跑核对过）。
func TestOpenAIImagesSafetyRefusalForkEveryExitStillFailsOver(t *testing.T) {
	refusals := []struct {
		name   string
		status int
		body   string
	}{
		{"403_moderation_blocked", http.StatusForbidden, `{"error":{"message":"Your request was rejected by the safety system.","type":"image_generation_user_error","code":"moderation_blocked"}}`},
		{"403_usage_policy_envelope", http.StatusForbidden, `{"type":"error","error":{"type":"permission_error","message":"This request violates our Usage Policy"}}`},
		{"429_choices_content_filter", http.StatusTooManyRequests, `{"error":{"message":"filtered","type":"server_error"},"choices":[{"finish_reason":"content_filter"}]}`},
		{"500_incomplete_content_filter", http.StatusInternalServerError, `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"error":{"message":"filtered","type":"server_error"}}`},
	}
	for _, exit := range []struct {
		name         string
		responsesAPI bool
		account      func() *Account
		request      string
	}{
		{"codex_stream", false, directImagesTestAccount, `{"model":"gpt-image-2","prompt":"draw","stream":true}`},
		{"codex_non_stream", false, directImagesTestAccount, `{"model":"gpt-image-2","prompt":"draw"}`},
		{"responses_bridge", true, directImagesTestAccount, `{"model":"gpt-image-1","prompt":"draw"}`},
		{"direct_gpt_image_2_6", true, directImagesTestAccount, `{"model":"gpt-image-2.6-flare","prompt":"draw"}`},
		{"api_key", true, newOpenAIImagesAPIKeyAccount, `{"model":"gpt-image-2","prompt":"draw"}`},
	} {
		for _, refusal := range refusals {
			t.Run(exit.name+"/"+refusal.name, func(t *testing.T) {
				body := []byte(exit.request)
				c, rec := newOpenAIImagesTestContext(t, body)
				c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: exit.responsesAPI}})
				MarkOpenAIImagesLegacyRetryAfter(c)
				svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: &http.Response{
					StatusCode: refusal.status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(refusal.body)),
				}})
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)

				ctx := WithOpenAIImagesPlainRequestTimeoutAsUserError(WithOpenAIImagesEndpoint(context.Background()))
				result, err := svc.ForwardImages(ctx, c, exit.account(), body, parsed, "")

				require.Nil(t, result)
				var failoverErr *UpstreamFailoverError
				require.ErrorAs(t, err, &failoverErr)
				require.Equal(t, refusal.status, failoverErr.StatusCode)
				require.Equal(t, refusal.body, string(failoverErr.ResponseBody))
				require.Empty(t, rec.Body.String(), "换号之前不能写响应")
			})
		}
	}
}

// 400 本来就不换号，但 codex images 端点的流式出口合并前会照常处理账号：命中临时停调规则时写模型冷却并
// 换号（合并前的提交上实跑：规则 5 分钟，写 gpt-image-2 冷却，两个号都失败后回 502）。
func TestOpenAIImagesSafetyRefusalForkKeepsAccountHandling(t *testing.T) {
	const blocked = `{"error":{"message":"Your request was rejected by the safety system.","type":"image_generation_user_error","code":"moderation_blocked"}}`
	run := func(t *testing.T, images bool, model string) (*oauth429RateLimitRepo, *httptest.ResponseRecorder, error) {
		repo := &oauth429RateLimitRepo{}
		svc := newOpenAIImagesTestService(nil)
		svc.rateLimitService = NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		account := directImagesTestAccount()
		account.Credentials["temp_unschedulable_enabled"] = true
		account.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
			"error_code": float64(http.StatusBadRequest), "keywords": []any{"safety"}, "duration_minutes": float64(5),
		}}
		requestBody := []byte(`{"model":"` + model + `"}`)
		c, rec := newOpenAIImagesTestContext(t, requestBody)
		if images {
			MarkOpenAIImagesLegacyRetryAfter(c)
		}
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(blocked)),
		}
		_, err := svc.handleErrorResponse(context.Background(), resp, c, account, requestBody)
		return repo, rec, err
	}

	t.Run("images", func(t *testing.T) {
		repo, rec, err := run(t, true, "gpt-image-2")
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr)
		require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
		require.Empty(t, rec.Body.String())
		require.Equal(t, 1, repo.setModelRateLimitCalls)
		require.Equal(t, "gpt-image-2", repo.lastModelRateLimitKey)
		require.WithinDuration(t, time.Now().Add(5*time.Minute), repo.lastModelRateLimitedUntil, 5*time.Second)
	})
	t.Run("other_routes_follow_upstream", func(t *testing.T) {
		repo, rec, err := run(t, false, "gpt-5.5")
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, blocked, rec.Body.String())
		require.Zero(t, repo.setModelRateLimitCalls)
	})
}

// codex images 端点的流式出口走通用 handleErrorResponse：生图请求保持合并前的 502 通用文案，
// 其余链路是上游的「原状态码 + 上游文案」。上游 v0.2.33（cb06cf9f9）起对生图模型名不再认 Claude
// safeguard，所以「其余链路」这一半用文本模型。
func TestOpenAIImagesClaudeSafeguardForkHandleErrorResponse(t *testing.T) {
	const blocked = `{"error":{"type":"invalid_request_error","message":"Output blocked by content filtering policy"}}`
	svc := &OpenAIGatewayService{cfg: &config.Config{}}

	legacy, legacyErr := runOpenAIImagesRetryAfterForkErrorResponse(t, svc, true, http.StatusForbidden, nil, blocked)
	require.Error(t, legacyErr)
	require.Equal(t, http.StatusBadGateway, legacy.Code)
	require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream access forbidden, please contact administrator"}}`, legacy.Body.String())

	upstream, upstreamErr := runOpenAIImagesRetryAfterForkErrorResponseForModel(t, svc, "gpt-5.5", false, http.StatusForbidden, nil, blocked)
	require.Error(t, upstreamErr)
	require.Equal(t, http.StatusForbidden, upstream.Code)
	require.Contains(t, upstream.Body.String(), "Output blocked by content filtering policy")
}

func TestOpenAIImagesClaudeSafeguardForkHookLines(t *testing.T) {
	predicate, err := os.ReadFile("openai_images_request_timeout_fork.go")
	require.NoError(t, err)
	require.Contains(t, string(predicate), "!s.openAIImagesFailoverDespiteSafetyRefusal(account, statusCode, upstreamMsg, upstreamBody)")

	src, err := os.ReadFile("openai_gateway_upstream_errors.go")
	require.NoError(t, err)
	text := string(src)
	start := strings.Index(text, "func (s *OpenAIGatewayService) handleErrorResponse(")
	require.GreaterOrEqual(t, start, 0)
	end := strings.Index(text[start+10:], "\nfunc ")
	require.Positive(t, end)
	body := text[start : start+10+end]
	require.Equal(t, 1, strings.Count(body, "safeguardHit := markClaudeSafeguardOutsideOpenAIImages(c, account, resp.StatusCode, body, markModels...)"))
	require.NotContains(t, body, "MarkClaudeSafeguardErrorForAccount(")
	require.Equal(t, 1, strings.Count(body, `openAISafetyHit = markOpenAISafetyOutsideOpenAIImages(c, resp.StatusCode, body, resp.Header.Get("x-request-id"))`))
	require.NotContains(t, body, "MarkOpenAIUpstreamSafetyEvent(")
}
