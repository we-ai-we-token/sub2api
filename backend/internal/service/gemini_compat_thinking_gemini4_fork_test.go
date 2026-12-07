//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gemini-go 上 Gemini 4 各模型支持的思考档位（不支持的上游直接 400）：
//   - argon / carbon：low / medium / high
//   - neon / hydrogen：low / medium / high / xhigh
//
// 都不支持 minimal，都不接受 thinkingBudget。下表期望值逐格手写。
func TestGeminiChatCompat_Gemini4ThinkingLevelMatrix(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
	}{
		{"gemini-4-argon", "none", "low"},
		{"gemini-4-argon", "minimal", "low"},
		{"gemini-4-argon", "low", "low"},
		{"gemini-4-argon", "medium", "medium"},
		{"gemini-4-argon", "high", "high"},
		{"gemini-4-argon", "xhigh", "high"},

		{"gemini-4-carbon", "none", "low"},
		{"gemini-4-carbon", "minimal", "low"},
		{"gemini-4-carbon", "low", "low"},
		{"gemini-4-carbon", "medium", "medium"},
		{"gemini-4-carbon", "high", "high"},
		{"gemini-4-carbon", "xhigh", "high"},

		{"gemini-4-neon", "none", "low"},
		{"gemini-4-neon", "minimal", "low"},
		{"gemini-4-neon", "low", "low"},
		{"gemini-4-neon", "medium", "medium"},
		{"gemini-4-neon", "high", "high"},
		{"gemini-4-neon", "xhigh", "xhigh"},

		{"gemini-4-hydrogen", "none", "low"},
		{"gemini-4-hydrogen", "minimal", "low"},
		{"gemini-4-hydrogen", "low", "low"},
		{"gemini-4-hydrogen", "medium", "medium"},
		{"gemini-4-hydrogen", "high", "high"},
		{"gemini-4-hydrogen", "xhigh", "xhigh"},
	}
	for _, stream := range []bool{false, true} {
		mode := "buffered"
		if stream {
			mode = "stream"
		}
		for _, tt := range tests {
			t.Run(mode+"/"+tt.model+"/"+tt.effort, func(t *testing.T) {
				body := `{"model":"` + tt.model + `","reasoning_effort":"` + tt.effort + `","messages":[{"role":"user","content":"hi"}]}`
				if stream {
					body = `{"model":"` + tt.model + `","stream":true,"reasoning_effort":"` + tt.effort + `","messages":[{"role":"user","content":"hi"}]}`
				}
				sent, _, result, _ := forkGeminiChatSend(t, nil, geminiCompatThinkingTestAccount(), body)
				cfg := gjson.GetBytes(sent, "generationConfig.thinkingConfig")
				require.Equal(t, tt.want, cfg.Get("thinkingLevel").String(), cfg.Raw)
				require.NotContains(t, string(sent), "thinkingBudget")
				require.NotContains(t, string(sent), "thinking_budget")
				require.Equal(t, stream, cfg.Get("includeThoughts").Bool(), cfg.Raw)
				require.Equal(t, tt.want, optionalStringValue(result.ReasoningEffort))
			})
		}
	}
}

// chat 入口直接传 reasoning_effort=max 时与 xhigh 同档。
func TestGeminiChatCompat_Gemini4MaxEffort(t *testing.T) {
	tests := []struct{ model, want string }{
		{"gemini-4-argon", "high"},
		{"gemini-4-carbon", "high"},
		{"gemini-4-neon", "xhigh"},
		{"gemini-4-hydrogen", "xhigh"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			body := `{"model":"` + tt.model + `","reasoning_effort":"max","messages":[{"role":"user","content":"hi"}]}`
			sent, _, result, _ := forkGeminiChatSend(t, nil, geminiCompatThinkingTestAccount(), body)
			require.Equal(t, tt.want, gjson.GetBytes(sent, "generationConfig.thinkingConfig.thinkingLevel").String(), string(sent))
			require.NotContains(t, string(sent), "thinkingBudget")
			require.Equal(t, tt.want, optionalStringValue(result.ReasoningEffort))
		})
	}
}

// 没给 reasoning_effort 时仍交给上游默认档位（不写 thinkingLevel），与改动前一致。
func TestGeminiChatCompat_Gemini4NoEffortLeavesLevelToUpstream(t *testing.T) {
	for _, model := range []string{"gemini-4-argon", "gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen"} {
		t.Run(model, func(t *testing.T) {
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
			sent, _, result, _ := forkGeminiChatSend(t, nil, geminiCompatThinkingTestAccount(), body)
			require.False(t, gjson.GetBytes(sent, "generationConfig.thinkingConfig").Exists(), string(sent))
			require.Nil(t, result.ReasoningEffort)
		})
	}
}

// 非 gemini-4 模型、带档位后缀的名字、未登记的 gemini-4 变体：gemini 平台的结果与改动前逐格相同。
func TestGeminiChatCompat_NonGemini4ThinkingUnchanged(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		effort     string
		wantLevel  string
		wantBudget int64
	}{
		{name: "3 pro medium raised", model: "gemini-3-pro-preview", effort: "medium", wantLevel: "high"},
		{name: "3.1 pro medium kept", model: "gemini-3.1-pro-preview", effort: "medium", wantLevel: "medium"},
		{name: "3.8 flash xhigh", model: "gemini-3.8-flash", effort: "xhigh", wantLevel: "high"},
		{name: "3.8 flash minimal", model: "gemini-3.8-flash", effort: "minimal", wantLevel: "minimal"},
		{name: "3 pro minimal", model: "gemini-3-pro-preview", effort: "minimal", wantLevel: "low"},
		{name: "suffixed name keeps upstream tier", model: "gemini-4-neon-high", effort: "xhigh"},
		{name: "unlisted gemini-4 variant medium", model: "gemini-4-argon-cyber", effort: "medium", wantLevel: "high"},
		{name: "unlisted gemini-4 variant xhigh", model: "gemini-4-neon-preview", effort: "xhigh", wantLevel: "high"},
		{name: "2.5 pro xhigh budget", model: "gemini-2.5-pro", effort: "xhigh", wantBudget: 32768},
		{name: "2.5 flash medium budget", model: "gemini-2.5-flash", effort: "medium", wantBudget: 8192},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"model":"` + tt.model + `","reasoning_effort":"` + tt.effort + `","messages":[{"role":"user","content":"hi"}]}`
			sent, _, _, _ := forkGeminiChatSend(t, nil, geminiCompatThinkingTestAccount(), body)
			cfg := gjson.GetBytes(sent, "generationConfig.thinkingConfig")
			require.Equal(t, tt.wantLevel, cfg.Get("thinkingLevel").String(), cfg.Raw)
			if tt.wantBudget == 0 {
				require.False(t, cfg.Get("thinkingBudget").Exists(), cfg.Raw)
			} else {
				require.Equal(t, tt.wantBudget, cfg.Get("thinkingBudget").Int(), cfg.Raw)
			}
		})
	}
}

// Anthropic 格式（/v1/messages）：effort 原值与 budget_tokens 推档的结果同样过 Gemini 4 档位表。
func TestGeminiMessagesForward_Gemini4ThinkingLevels(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		thinking string
		want     string
	}{
		{name: "neon xhigh", model: "gemini-4-neon", thinking: `"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"}`, want: "xhigh"},
		{name: "hydrogen max", model: "gemini-4-hydrogen", thinking: `"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`, want: "xhigh"},
		{name: "neon uppercase xhigh", model: "gemini-4-neon", thinking: `"output_config":{"effort":" XHIGH "}`, want: "xhigh"},
		{name: "argon max", model: "gemini-4-argon", thinking: `"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`, want: "high"},
		{name: "carbon xhigh", model: "gemini-4-carbon", thinking: `"output_config":{"effort":"xhigh"}`, want: "high"},
		{name: "neon high", model: "gemini-4-neon", thinking: `"output_config":{"effort":"high"}`, want: "high"},
		{name: "argon medium", model: "gemini-4-argon", thinking: `"output_config":{"effort":"medium"}`, want: "medium"},
		{name: "hydrogen medium", model: "gemini-4-hydrogen", thinking: `"output_config":{"effort":"medium"}`, want: "medium"},
		{name: "argon minimal", model: "gemini-4-argon", thinking: `"output_config":{"effort":"minimal"}`, want: "low"},
		{name: "neon disabled beats effort", model: "gemini-4-neon", thinking: `"thinking":{"type":"disabled"},"output_config":{"effort":"max"}`, want: "low"},
		{name: "argon budget 1024", model: "gemini-4-argon", thinking: `"thinking":{"type":"enabled","budget_tokens":1024}`, want: "low"},
		{name: "argon budget 4096", model: "gemini-4-argon", thinking: `"thinking":{"type":"enabled","budget_tokens":4096}`, want: "medium"},
		{name: "neon budget 8192", model: "gemini-4-neon", thinking: `"thinking":{"type":"enabled","budget_tokens":8192}`, want: "medium"},
		{name: "neon budget 31999", model: "gemini-4-neon", thinking: `"thinking":{"type":"enabled","budget_tokens":31999}`, want: "high"},
		{name: "hydrogen budget 4096 with xhigh effort", model: "gemini-4-hydrogen", thinking: `"thinking":{"type":"enabled","budget_tokens":4096},"output_config":{"effort":"xhigh"}`, want: "xhigh"},
		{name: "carbon no thinking", model: "gemini-4-carbon", thinking: ``, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			body := `{"model":"` + tt.model + `","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`
			if tt.thinking != "" {
				body = `{"model":"` + tt.model + `","max_tokens":1024,` + tt.thinking + `,"messages":[{"role":"user","content":"hi"}]}`
			}
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`)),
			}}}
			svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/messages", []byte(body))

			result, err := svc.Forward(context.Background(), c, geminiCompatThinkingTestAccount(), []byte(body))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Len(t, upstream.requestBodies, 1)
			sent := upstream.requestBodies[0]
			require.Equal(t, tt.want, gjson.GetBytes(sent, "generationConfig.thinkingConfig.thinkingLevel").String(), string(sent))
			require.NotContains(t, string(sent), "thinkingBudget")
			require.Equal(t, tt.want, optionalStringValue(result.ReasoningEffort))
		})
	}
}

// 签名降级重试从原始 Claude 请求重算思考参数，重试的每一次都要过 Gemini 4 档位表。
func TestGeminiMessagesForward_Gemini4SignatureRetryKeepsXHigh(t *testing.T) {
	gin.SetMode(gin.TestMode)
	signatureErr := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"Function call is missing a thought_signature","status":"INVALID_ARGUMENT"}}`)),
		}
	}
	okBody := "data: " + `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}` + "\n\n"
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{
		signatureErr(),
		signatureErr(),
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(okBody)),
		},
	}}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
	body := []byte(`{"model":"gemini-4-neon","stream":true,"max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"},"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"T","signature":""},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"found"}]}
	]}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/messages", body)

	result, err := svc.Forward(context.Background(), c, geminiCompatThinkingTestAccount(), body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, upstream.requestBodies, 3)
	for i, sent := range upstream.requestBodies {
		cfg := gjson.GetBytes(sent, "generationConfig.thinkingConfig")
		require.Equal(t, "xhigh", cfg.Get("thinkingLevel").String(), "request %d: %s", i, cfg.Raw)
		require.True(t, cfg.Get("includeThoughts").Bool(), "request %d: %s", i, cfg.Raw)
		require.NotContains(t, string(sent), "thinkingBudget", "request %d", i)
	}
	require.Equal(t, "xhigh", optionalStringValue(result.ReasoningEffort))
}

// gemini 平台原生 /v1beta：只有 gemini 平台账号、映射后的上游模型是支持 xhigh 的 Gemini 4（neon / hydrogen）
// 时才把客户端发的 thinkingLevel=xhigh 记成 xhigh（reasoning_effort 列）；其余模型（argon、3.x、生图）
// 与改动前一样记空。
func TestGeminiNativeForward_RecordsXHighReasoningEffort(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		mapping  map[string]any
		thinking map[string]any
		snake    bool
		want     string
	}{
		{name: "neon xhigh", model: "gemini-4-neon", thinking: map[string]any{"thinkingLevel": "xhigh"}, want: "xhigh"},
		{name: "hydrogen uppercase xhigh", model: "gemini-4-hydrogen", thinking: map[string]any{"thinkingLevel": "XHIGH"}, want: "xhigh"},
		{name: "neon snake case xhigh", model: "gemini-4-neon", thinking: map[string]any{"thinking_level": "xhigh"}, snake: true, want: "xhigh"},
		{name: "alias mapped to neon", model: "my-neon", mapping: map[string]any{"my-neon": "gemini-4-neon"}, thinking: map[string]any{"thinkingLevel": "xhigh"}, want: "xhigh"},
		{name: "neon high unchanged", model: "gemini-4-neon", thinking: map[string]any{"thinkingLevel": "high"}, want: "high"},
		{name: "neon unknown level", model: "gemini-4-neon", thinking: map[string]any{"thinkingLevel": "ultra"}, want: ""},
		{name: "neon max is not a gemini level", model: "gemini-4-neon", thinking: map[string]any{"thinkingLevel": "max"}, want: ""},
		{name: "argon xhigh unchanged", model: "gemini-4-argon", thinking: map[string]any{"thinkingLevel": "xhigh"}, want: ""},
		{name: "3.1 pro xhigh unchanged", model: "gemini-3.1-pro-preview", thinking: map[string]any{"thinkingLevel": "xhigh"}, want: ""},
		{name: "image model xhigh unchanged", model: "gemini-3-pro-image-preview", thinking: map[string]any{"thinkingLevel": "xhigh"}, want: ""},
	}
	for _, provider := range []string{"api_key", "oauth_code_assist"} {
		for _, tt := range tests {
			t.Run(provider+"/"+tt.name, func(t *testing.T) {
				account := geminiCompatThinkingTestAccount()
				if provider == "oauth_code_assist" {
					if tt.mapping != nil {
						t.Skip("OAuth 账号转发时不做账号映射")
					}
					account.Type = AccountTypeOAuth
					account.Credentials = map[string]any{"access_token": "test-token", "project_id": "test-project"}
				}
				if tt.mapping != nil {
					account.Credentials["model_mapping"] = tt.mapping
				}
				result := forkGeminiNativeForward(t, account, tt.model, tt.thinking, tt.snake)
				require.Equal(t, tt.want, optionalStringValue(result.ReasoningEffort))
				if tt.want == "" {
					require.Nil(t, result.ReasoningEffort)
				}
			})
		}
	}
}

func forkGeminiNativeForward(t *testing.T, account *Account, model string, thinking map[string]any, snake bool) *ForwardResult {
	t.Helper()
	gin.SetMode(gin.TestMode)
	request := map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]string{"text": "hello"}}}},
	}
	if snake {
		request["generation_config"] = map[string]any{"thinking_config": thinking}
	} else {
		request["generationConfig"] = map[string]any{"thinkingConfig": thinking}
	}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/"+model+":generateContent", body)
	respBody := `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`
	contentType := "application/json"
	if account.Type == AccountTypeOAuth && account.GetCredential("project_id") != "" {
		respBody = "data: " + `{"response":` + respBody + `}` + "\n\n"
		contentType = "text/event-stream"
	}
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
	}}}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}, tokenProvider: &GeminiTokenProvider{}}

	result, err := svc.ForwardNative(context.Background(), c, account, model, "generateContent", false, body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, upstream.requestBodies, 1)
	return result
}

// 范围约束：antigravity 平台的原生 /v1beta 不在本次改动范围内，xhigh 仍不记录。
// OAuth 账号走 antigravityGatewayService.ForwardGemini；API Key 账号走 geminiCompatService.ForwardNative
// （gemini_v1beta_handler.go 只把非 API Key 的 antigravity 账号交给 ForwardGemini），两条都要钉住。
func TestAntigravityNativeForward_XHighRecordingUnchanged(t *testing.T) {
	t.Run("oauth via ForwardGemini", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh"}}}`)
		const model = "gemini-3.1-pro-high"
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/"+model+":generateContent", body)
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: " + `{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}}` + "\n\n")),
		}}}
		svc := newAntigravityCompatService(config.GatewayConfig{}, upstream)

		result, err := svc.ForwardGemini(context.Background(), c, newAntigravityCompatAccount(AccountTypeOAuth), model, "generateContent", false, body, false)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Nil(t, result.ReasoningEffort)
	})
	t.Run("api key via ForwardNative", func(t *testing.T) {
		account := &Account{
			ID: 612, Platform: PlatformAntigravity, Type: AccountTypeAPIKey, Concurrency: 1,
			Credentials: map[string]any{"api_key": "antigravity-api-key"},
		}
		for _, model := range []string{"gemini-4-neon", "gemini-4-hydrogen"} {
			result := forkGeminiNativeForward(t, account, model, map[string]any{"thinkingLevel": "xhigh"}, false)
			require.Nil(t, result.ReasoningEffort, model)
		}
	})
}

func TestGemini4ThinkingModel(t *testing.T) {
	tests := []struct {
		model         string
		known, xhighs bool
	}{
		{"gemini-4-argon", true, false},
		{"gemini-4-carbon", true, false},
		{"gemini-4-neon", true, true},
		{"gemini-4-hydrogen", true, true},
		{" Models/GEMINI-4-NEON ", true, true},
		{"models/gemini-4-carbon", true, false},
		{"gemini-4-neon-high", false, false},
		{"gemini-4-argon-cyber", false, false},
		{"gemini-4", false, false},
		{"gemini-3.1-pro-preview", false, false},
	}
	for _, tt := range tests {
		known, xhigh := gemini4ThinkingModel(tt.model)
		require.Equal(t, tt.known, known, tt.model)
		require.Equal(t, tt.xhighs, xhigh, tt.model)
	}
}

// 同一个 gin.Context 上 failover 换号：前一个号把请求标成可保活，换到映射成生图模型的号时要撤销。
func TestGeminiChatCompatForkRequestPolicy_ResetsKeepaliveMarkPerAttempt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"model":"banana-pro","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", []byte(body))
	textAccount := geminiCompatThinkingTestAccount()
	textAccount.Credentials["model_mapping"] = map[string]any{"banana-pro": "gemini-4-neon"}
	imageAccount := geminiCompatThinkingTestAccount()
	imageAccount.Credentials["model_mapping"] = map[string]any{"banana-pro": "gemini-3-pro-image-preview"}

	var ccReq apicompat.ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(body), &ccReq))

	textReq := &apicompat.AnthropicRequest{MaxTokens: 8192}
	geminiChatCompatApplyForkRequestPolicy(c, textAccount, &ccReq, nil, textReq)
	require.True(t, c.GetBool(geminiChatCompatKeepaliveContextKey))
	require.Zero(t, textReq.MaxTokens)

	imageReq := &apicompat.AnthropicRequest{MaxTokens: 8192}
	geminiChatCompatApplyForkRequestPolicy(c, imageAccount, &ccReq, nil, imageReq)
	require.False(t, c.GetBool(geminiChatCompatKeepaliveContextKey))
	require.Equal(t, 8192, imageReq.MaxTokens)
}
