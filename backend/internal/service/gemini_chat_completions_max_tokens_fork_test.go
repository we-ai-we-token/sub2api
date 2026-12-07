//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// forkGeminiChatSend 走一遍 gemini 平台的 chat/completions 兼容链路，返回发给上游的请求体
// 以及 gemini 请求在上游请求体里的 JSON 路径前缀（Code Assist 会包一层 request）。
func forkGeminiChatSend(t *testing.T, cfg *config.Config, account *Account, body string) (sent []byte, prefix string, result *ForwardResult, clientBody string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	codeAssist := account.Type == AccountTypeOAuth && account.GetCredential("project_id") != ""
	respBody := `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`
	if codeAssist {
		respBody = `{"response":` + respBody + `}`
	}
	contentType := "application/json"
	if codeAssist || gjson.Get(body, "stream").Bool() {
		respBody = "data: " + respBody + "\n\n"
		contentType = "text/event-stream"
	}
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
	}}}
	if cfg == nil {
		cfg = &config.Config{}
	}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: cfg, tokenProvider: &GeminiTokenProvider{}}
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", []byte(body))

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, upstream.requestBodies, 1)
	if codeAssist {
		prefix = "request."
	}
	return upstream.requestBodies[0], prefix, result, recorder.Body.String()
}

func forkGeminiChatAccounts() map[string]func() *Account {
	return map[string]func() *Account{
		"api_key": geminiCompatThinkingTestAccount,
		"oauth_ai_studio": func() *Account {
			account := geminiCompatThinkingTestAccount()
			account.Type = AccountTypeOAuth
			account.Credentials = map[string]any{"access_token": "test-token"}
			return account
		},
		"oauth_code_assist": func() *Account {
			account := geminiCompatThinkingTestAccount()
			account.Type = AccountTypeOAuth
			account.Credentials = map[string]any{"access_token": "test-token", "project_id": "test-project"}
			return account
		},
	}
}

// 客户端没给 max_tokens / max_completion_tokens 时不写 maxOutputTokens（交给上游按模型上限），
// 给了就照原值透传。期望值手写。
func TestGeminiChatCompatMaxTokens_ClientLimitOrNone(t *testing.T) {
	tests := []struct {
		name    string
		extra   string
		want    int64 // 0 表示请求体里不应出现 maxOutputTokens
		wantMsg string
	}{
		{name: "no limit", extra: ``},
		{name: "no limit stream", extra: `,"stream":true`},
		{name: "explicit null", extra: `,"max_tokens":null,"max_completion_tokens":null`},
		{name: "max_tokens 1000", extra: `,"max_tokens":1000`, want: 1000},
		{name: "max_completion_tokens only", extra: `,"max_completion_tokens":3000`, want: 3000},
		{name: "max_completion_tokens wins", extra: `,"max_tokens":1000,"max_completion_tokens":2000`, want: 2000},
		{name: "max_completion_tokens wins even when smaller", extra: `,"max_tokens":2000,"max_completion_tokens":1000`, want: 1000},
		{name: "max_completion_tokens zero means none", extra: `,"max_tokens":1000,"max_completion_tokens":0`},
		{name: "small value passes through exactly", extra: `,"max_tokens":50`, want: 50},
		{name: "large value passes through", extra: `,"max_tokens":65536`, want: 65536},
		{name: "zero counts as none", extra: `,"max_tokens":0`},
	}
	for accountName, newAccount := range forkGeminiChatAccounts() {
		for _, model := range []string{"gemini-4-neon", "gemini-4-argon", "gemini-3.8-flash"} {
			for _, tt := range tests {
				t.Run(accountName+"/"+model+"/"+tt.name, func(t *testing.T) {
					body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]` + tt.extra + `}`
					sent, prefix, _, _ := forkGeminiChatSend(t, nil, newAccount(), body)
					got := gjson.GetBytes(sent, prefix+"generationConfig.maxOutputTokens")
					if tt.want == 0 {
						require.False(t, got.Exists(), "maxOutputTokens must be omitted: %s", sent)
						return
					}
					require.True(t, got.Exists(), string(sent))
					require.Equal(t, tt.want, got.Int(), string(sent))
				})
			}
		}
	}
}

// 没给上限时只去掉 maxOutputTokens，同一个 generationConfig 里的其它字段照常下发。
func TestGeminiChatCompatMaxTokens_OmissionKeepsOtherGenerationConfig(t *testing.T) {
	body := `{"model":"gemini-4-neon","reasoning_effort":"high","temperature":0.3,"messages":[{"role":"user","content":"hi"}]}`
	sent, _, _, _ := forkGeminiChatSend(t, nil, geminiCompatThinkingTestAccount(), body)
	cfg := gjson.GetBytes(sent, "generationConfig")
	require.False(t, cfg.Get("maxOutputTokens").Exists(), cfg.Raw)
	require.Equal(t, 0.3, cfg.Get("temperature").Float(), cfg.Raw)
	require.Equal(t, "high", cfg.Get("thinkingConfig.thinkingLevel").String(), cfg.Raw)
}

// 生图模型（含经账号映射才落到生图模型的别名）保持原有行为：缺省 8192、128 下限，逐字节不变。
func TestGeminiChatCompatMaxTokens_ImageModelsKeepLegacyLimit(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		mapping map[string]any
		extra   string
		want    int64
	}{
		{name: "pro image default", model: "gemini-3-pro-image-preview", want: 8192},
		{name: "flash image default", model: "gemini-3.1-flash-image-preview", want: 8192},
		{name: "nano banana default", model: "gemini-nano-banana-2.1", want: 8192},
		{name: "image floor kept", model: "gemini-3-pro-image-preview", extra: `,"max_tokens":50`, want: 128},
		{name: "image explicit kept", model: "gemini-3-pro-image-preview", extra: `,"max_tokens":1000`, want: 1000},
		{name: "alias mapped to image", model: "banana-pro", mapping: map[string]any{"banana-pro": "gemini-3-pro-image-preview"}, want: 8192},
		{name: "image upstream alias", model: "gemini-3-pro-image-preview", mapping: map[string]any{"gemini-3-pro-image-preview": "gemini-image-pro"}, want: 8192},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := geminiCompatThinkingTestAccount()
			if tt.mapping != nil {
				account.Credentials["model_mapping"] = tt.mapping
			}
			body := `{"model":"` + tt.model + `","messages":[{"role":"user","content":"draw a cat"}]` + tt.extra + `}`
			sent, _, _, _ := forkGeminiChatSend(t, nil, account, body)
			require.Equal(t, tt.want, gjson.GetBytes(sent, "generationConfig.maxOutputTokens").Int(), string(sent))
		})
	}
}

// 上游 v0.2.27（e40a84eda）在共用的 ResponsesToAnthropicRequest 里按 thinking budget 抬高 max_tokens
// （budget+1000）。生图模型带 reasoning_effort 时也要保持合并前的 maxOutputTokens：缺省 8192、128 下限、
// 客户端值原样。期望值是在合并前的提交上实跑出来的，手写钉死。
func TestGeminiChatCompatMaxTokens_ImageModelsIgnoreThinkingBudgetRaise(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		extra  string
		want   int64
	}{
		{name: "high default", effort: "high", want: 8192},
		{name: "xhigh default", effort: "xhigh", want: 8192},
		{name: "max default", effort: "max", want: 8192},
		{name: "none default", effort: "none", want: 8192},
		{name: "minimal default", effort: "minimal", want: 8192},
		{name: "medium default", effort: "medium", want: 8192},
		{name: "low default", effort: "low", want: 8192},
		{name: "medium below budget", effort: "medium", extra: `,"max_tokens":1000`, want: 1000},
		{name: "medium at budget", effort: "medium", extra: `,"max_tokens":4096`, want: 4096},
		{name: "high floor kept", effort: "high", extra: `,"max_tokens":50`, want: 128},
		{name: "high below budget", effort: "high", extra: `,"max_tokens":10240`, want: 10240},
		{name: "high max_completion_tokens", effort: "high", extra: `,"max_completion_tokens":3000`, want: 3000},
		{name: "high max_completion_tokens zero", effort: "high", extra: `,"max_tokens":1000,"max_completion_tokens":0`, want: 8192},
		{name: "xhigh below budget", effort: "xhigh", extra: `,"max_tokens":20000`, want: 20000},
		{name: "xhigh above budget", effort: "xhigh", extra: `,"max_tokens":40000`, want: 40000},
	}
	for accountName, newAccount := range forkGeminiChatAccounts() {
		for _, model := range []string{"gemini-3-pro-image-preview", "gemini-3.1-flash-image-preview"} {
			for _, tt := range tests {
				for _, stream := range []bool{false, true} {
					name := accountName + "/" + model + "/" + tt.name
					if stream {
						name += "/stream"
					}
					t.Run(name, func(t *testing.T) {
						body := `{"model":"` + model + `","reasoning_effort":"` + tt.effort + `","messages":[{"role":"user","content":"draw a cat"}]` + tt.extra
						if stream {
							body += `,"stream":true`
						}
						body += `}`
						sent, prefix, _, _ := forkGeminiChatSend(t, nil, newAccount(), body)
						require.Equal(t, tt.want, gjson.GetBytes(sent, prefix+"generationConfig.maxOutputTokens").Int(), string(sent))
					})
				}
			}
		}
	}

	// 经账号映射 / 渠道映射才落到生图模型的请求同样还原。
	t.Run("alias mapped to image", func(t *testing.T) {
		account := geminiCompatThinkingTestAccount()
		account.Credentials["model_mapping"] = map[string]any{"banana-pro": "gemini-3-pro-image-preview"}
		body := `{"model":"banana-pro","reasoning_effort":"xhigh","messages":[{"role":"user","content":"draw a cat"}]}`
		sent, _, _, _ := forkGeminiChatSend(t, nil, account, body)
		require.Equal(t, int64(8192), gjson.GetBytes(sent, "generationConfig.maxOutputTokens").Int(), string(sent))
	})
	t.Run("channel mapped image", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)),
		}}}
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
		body := `{"model":"nano-banana-pro-preview","reasoning_effort":"high","messages":[{"role":"user","content":"draw a cat"}]}`
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", []byte(body))
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, "gemini-3-pro-image-preview"))
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiCompatThinkingTestAccount(), []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Len(t, upstream.requestBodies, 1)
		require.Equal(t, int64(8192), gjson.GetBytes(upstream.requestBodies[0], "generationConfig.maxOutputTokens").Int(), string(upstream.requestBodies[0]))
	})
}

// 渠道映射把生图模型名改成不带 image 字样的上游名时（handler 先 ReplaceModelInBody），
// 仍按渠道映射前客户端发的名字认作生图：保持缺省 8192，流里不写保活帧。
func TestGeminiChatCompatMaxTokens_ChannelMappedImageModelKeepsLegacy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		respBody := `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`
		contentType := "application/json"
		if stream {
			respBody = ": keepalive\n\n" + "data: " + respBody + "\n\n"
			contentType = "text/event-stream"
		}
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(respBody)),
		}}}
		cfg := &config.Config{}
		cfg.Gateway.GeminiChatKeepaliveEnabled = true
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: cfg}
		body := `{"model":"nano-banana-pro-preview","messages":[{"role":"user","content":"draw a cat"}]}`
		if stream {
			body = `{"model":"nano-banana-pro-preview","stream":true,"messages":[{"role":"user","content":"draw a cat"}]}`
		}
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", []byte(body))
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, "gemini-3-pro-image-preview"))

		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiCompatThinkingTestAccount(), []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Len(t, upstream.requestBodies, 1)
		require.Equal(t, int64(8192), gjson.GetBytes(upstream.requestBodies[0], "generationConfig.maxOutputTokens").Int(), string(upstream.requestBodies[0]))
		require.NotContains(t, recorder.Body.String(), ": keepalive")
	}
}
