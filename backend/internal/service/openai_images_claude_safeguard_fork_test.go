//go:build unit

package service

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// v0230ShouldFailoverOpenAIUpstreamResponse 是合并前（v0.2.30）共享换号谓词的副本，当裁判用：
// 与现在的上游版本只差开头那条 Claude safeguard 短路。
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
		`{"error":{"type":"server_error","message":"Upstream temporarily unavailable"}}`,
		`{"error":{"message":"bad request","type":"invalid_request_error"}}`,
	}
	shortCircuited := 0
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
					shortCircuited++
				}
			}
		}
	}
	require.Positive(t, shortCircuited, "上游的 safeguard 短路已不存在时，这个 hook 可以删掉")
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
	require.Contains(t, string(predicate), "!s.openAIImagesFailoverDespiteClaudeSafeguard(account, statusCode, upstreamMsg, upstreamBody)")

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
}
