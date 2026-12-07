//go:build unit

package service

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：gemini 平台 /v1/responses（上游 v0.2.28 的 ForwardAsResponses）上的二开策略。
// 期望值全部手写：输出上限不写死、Gemini 4 档位表、保活转发、生图模型回 400。

type forkGeminiRespUpstream struct {
	mu      sync.Mutex
	urls    []string
	headers []http.Header
	bodies  [][]byte
	respond func(idx int) *http.Response
}

func (u *forkGeminiRespUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.mu.Lock()
	idx := len(u.bodies)
	u.urls = append(u.urls, req.URL.String())
	u.headers = append(u.headers, req.Header.Clone())
	u.bodies = append(u.bodies, body)
	u.mu.Unlock()
	return u.respond(idx), nil
}

func (u *forkGeminiRespUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func (u *forkGeminiRespUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

// forkGeminiRespStateCache 记录 Responses 状态（previous_response_id）读写，代替 Redis。
type forkGeminiRespStateCache struct {
	GatewayCache
	mu   sync.Mutex
	sets []string
	gets []string
}

func (c *forkGeminiRespStateCache) SetGeminiResponsesState(_ context.Context, responseID string, _ []byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sets = append(c.sets, responseID)
	return nil
}

func (c *forkGeminiRespStateCache) GetGeminiResponsesState(_ context.Context, responseID string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets = append(c.gets, responseID)
	return nil, nil
}

const forkGeminiRespJSONBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5}}`

func forkGeminiRespOK(body, contentType string) func(int) *http.Response {
	return func(int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
	}
}

func forkGeminiRespConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.GeminiChatKeepaliveEnabled = true
	return cfg
}

type forkGeminiRespRun struct {
	upstream *forkGeminiRespUpstream
	state    *forkGeminiRespStateCache
	svc      *GeminiMessagesCompatService
	c        *gin.Context
	status   int
	body     string
	result   *ForwardResult
	err      error
	sentBody []byte
}

// forkGeminiRespForward 走一遍 gemini 平台的 /v1/responses 兼容链路。requestedModel 非空时
// 模拟 handler 的渠道映射：ctxkey.Model 是客户端发的名字，请求体里是映射后的名字。
func forkGeminiRespForward(t *testing.T, cfg *config.Config, account *Account, body, requestedModel string, respond func(int) *http.Response) *forkGeminiRespRun {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if cfg == nil {
		cfg = forkGeminiRespConfig()
	}
	upstream := &forkGeminiRespUpstream{respond: respond}
	state := &forkGeminiRespStateCache{}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cache: state, cfg: cfg, tokenProvider: &GeminiTokenProvider{}}
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", []byte(body))
	if requestedModel != "" {
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, requestedModel))
	}
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body))
	run := &forkGeminiRespRun{upstream: upstream, state: state, svc: svc, c: c, status: recorder.Code, body: recorder.Body.String(), result: result, err: err}
	if len(upstream.bodies) > 0 {
		run.sentBody = upstream.bodies[0]
	}
	return run
}

func forkGeminiRespAPIKeyAccount(baseURL string) *Account {
	creds := map[string]any{"api_key": "google-key-1"}
	if baseURL != "" {
		creds["base_url"] = baseURL
	}
	return &Account{ID: 5089, Name: "gemini-go", Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: creds, Concurrency: 1}
}

func forkGeminiRespAccounts() map[string]func() *Account {
	return map[string]func() *Account{
		"api_key_gemini_go": func() *Account { return forkGeminiRespAPIKeyAccount("http://gemini-go:8790") },
		"oauth_ai_studio": func() *Account {
			return &Account{ID: 7001, Platform: PlatformGemini, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "tok"}, Concurrency: 1}
		},
		"oauth_code_assist": func() *Account {
			return &Account{ID: 7002, Platform: PlatformGemini, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "tok", "project_id": "proj-1"}, Concurrency: 1}
		},
	}
}

// forkGeminiRespRespond 按账号形态给出上游成功响应：Code Assist 包一层 response 且总是 SSE。
func forkGeminiRespRespond(account *Account, stream bool) func(int) *http.Response {
	body := forkGeminiRespJSONBody
	codeAssist := account.Type == AccountTypeOAuth && account.GetCredential("project_id") != ""
	if codeAssist {
		body = `{"response":` + body + `}`
	}
	if codeAssist || stream {
		return forkGeminiRespOK("data: "+body+"\n\n", "text/event-stream")
	}
	return forkGeminiRespOK(body, "application/json")
}

func forkGeminiRespPrefix(account *Account) string {
	if account.Type == AccountTypeOAuth && account.GetCredential("project_id") != "" {
		return "request."
	}
	return ""
}

// 路由：gemini 账号走 Gemini 原生端点，不再走 Anthropic /v1/messages，也不把 Google key 发到 anthropic.com。
func TestGeminiResponsesFork_RoutesToGeminiNative(t *testing.T) {
	t.Run("api_key gemini-go", func(t *testing.T) {
		run := forkGeminiRespForward(t, nil, forkGeminiRespAPIKeyAccount("http://gemini-go:8790"),
			`{"model":"gemini-4-neon","input":"hello"}`, "", forkGeminiRespOK(forkGeminiRespJSONBody, "application/json"))
		require.NoError(t, run.err)
		require.Equal(t, http.StatusOK, run.status, run.body)
		require.Equal(t, []string{"http://gemini-go:8790/v1beta/models/gemini-4-neon:generateContent"}, run.upstream.urls)
		require.Equal(t, "google-key-1", run.upstream.headers[0].Get("x-goog-api-key"))
		require.Empty(t, run.upstream.headers[0].Get("x-api-key"))
		require.Empty(t, run.upstream.headers[0].Get("Authorization"))
		require.Equal(t, "response", gjson.Get(run.body, "object").String(), run.body)
		require.Equal(t, "hi", gjson.Get(run.body, "output.0.content.0.text").String(), run.body)
		require.NotNil(t, run.result)
		require.Equal(t, 12, run.result.Usage.InputTokens)
		require.Equal(t, 5, run.result.Usage.OutputTokens)
		require.Equal(t, "gemini-4-neon", run.result.Model)
		require.Equal(t, "gemini-4-neon", run.result.UpstreamModel)
	})
	t.Run("api_key empty base_url", func(t *testing.T) {
		run := forkGeminiRespForward(t, nil, forkGeminiRespAPIKeyAccount(""),
			`{"model":"gemini-4-neon","input":"hello"}`, "", forkGeminiRespOK(forkGeminiRespJSONBody, "application/json"))
		require.NoError(t, run.err)
		require.Equal(t, []string{"https://generativelanguage.googleapis.com/v1beta/models/gemini-4-neon:generateContent"}, run.upstream.urls)
		require.NotContains(t, run.upstream.urls[0], "anthropic.com")
		require.Equal(t, "google-key-1", run.upstream.headers[0].Get("x-goog-api-key"))
		require.Empty(t, run.upstream.headers[0].Get("x-api-key"))
	})
	t.Run("oauth ai studio", func(t *testing.T) {
		account := forkGeminiRespAccounts()["oauth_ai_studio"]()
		run := forkGeminiRespForward(t, nil, account, `{"model":"gemini-2.5-pro","input":"hello"}`, "", forkGeminiRespRespond(account, false))
		require.NoError(t, run.err)
		require.Equal(t, []string{"https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent"}, run.upstream.urls)
		require.Equal(t, "Bearer tok", run.upstream.headers[0].Get("Authorization"))
		require.Empty(t, run.upstream.headers[0].Get("x-api-key"))
	})
	t.Run("oauth code assist non-stream", func(t *testing.T) {
		account := forkGeminiRespAccounts()["oauth_code_assist"]()
		run := forkGeminiRespForward(t, nil, account, `{"model":"gemini-2.5-pro","input":"hello"}`, "", forkGeminiRespRespond(account, false))
		require.NoError(t, run.err)
		require.Equal(t, http.StatusOK, run.status, run.body)
		require.Equal(t, []string{"https://cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse"}, run.upstream.urls)
		require.Equal(t, "Bearer tok", run.upstream.headers[0].Get("Authorization"))
		require.Equal(t, "proj-1", gjson.GetBytes(run.sentBody, "project").String(), string(run.sentBody))
		require.Equal(t, "response", gjson.Get(run.body, "object").String(), run.body)
		require.Equal(t, "hi", gjson.Get(run.body, "output.0.content.0.text").String(), run.body)
	})
}

// 输出上限：没给（或 ≤0）不写 maxOutputTokens；给了原值透传，不套 128 下限、不跟着思考预算抬高。
func TestGeminiResponsesFork_MaxOutputTokens(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  int64 // 0 表示请求体里不应出现 maxOutputTokens
	}{
		{name: "absent"},
		{name: "explicit null", extra: `,"max_output_tokens":null`},
		{name: "500", extra: `,"max_output_tokens":500`, want: 500},
		{name: "50 no floor", extra: `,"max_output_tokens":50`, want: 50},
		{name: "65536", extra: `,"max_output_tokens":65536`, want: 65536},
		{name: "zero means none", extra: `,"max_output_tokens":0`},
		{name: "high with 500 not raised", extra: `,"reasoning":{"effort":"high"},"max_output_tokens":500`, want: 500},
		{name: "high absent", extra: `,"reasoning":{"effort":"high"}`},
		{name: "xhigh absent", extra: `,"reasoning":{"effort":"xhigh"}`},
		{name: "medium with 1000 not raised", extra: `,"reasoning":{"effort":"medium"},"max_output_tokens":1000`, want: 1000},
	}
	for accountName, newAccount := range forkGeminiRespAccounts() {
		for _, model := range []string{"gemini-4-neon", "gemini-3.8-flash"} {
			for _, tt := range tests {
				for _, stream := range []bool{false, true} {
					name := accountName + "/" + model + "/" + tt.name
					if stream {
						name += "/stream"
					}
					t.Run(name, func(t *testing.T) {
						account := newAccount()
						body := `{"model":"` + model + `","input":"hello"` + tt.extra
						if stream {
							body += `,"stream":true`
						}
						body += `}`
						run := forkGeminiRespForward(t, nil, account, body, "", forkGeminiRespRespond(account, stream))
						require.NoError(t, run.err)
						require.Equal(t, http.StatusOK, run.status, run.body)
						require.Equal(t, 1, run.upstream.calls())
						got := gjson.GetBytes(run.sentBody, forkGeminiRespPrefix(account)+"generationConfig.maxOutputTokens")
						if tt.want == 0 {
							require.False(t, got.Exists(), "maxOutputTokens must be omitted: %s", run.sentBody)
							return
						}
						require.True(t, got.Exists(), string(run.sentBody))
						require.Equal(t, tt.want, got.Int(), string(run.sentBody))
					})
				}
			}
		}
	}
}

// Gemini 4 档位表经共用的 forwardClaudeBodyAsOpenAI hook 生效于 Responses：发出的 thinkingLevel 与
// 记录下来的 reasoning_effort。任何情况都不出现 thinkingBudget。
func TestGeminiResponsesFork_Gemini4ThinkingLevels(t *testing.T) {
	tests := []struct {
		model     string
		effort    string // 空表示不带 reasoning
		wantLevel string // 空表示不应写 thinkingLevel
		wantRec   string // 空表示 ReasoningEffort 为 nil
	}{
		{model: "gemini-4-argon", effort: "xhigh", wantLevel: "high", wantRec: "high"},
		{model: "gemini-4-argon", effort: "medium", wantLevel: "medium", wantRec: "medium"},
		{model: "gemini-4-carbon", effort: "medium", wantLevel: "medium", wantRec: "medium"},
		{model: "gemini-4-carbon", effort: "xhigh", wantLevel: "high", wantRec: "high"},
		{model: "gemini-4-neon", effort: "xhigh", wantLevel: "xhigh", wantRec: "xhigh"},
		{model: "gemini-4-neon", effort: "high", wantLevel: "high", wantRec: "high"},
		{model: "gemini-4-neon", effort: "low", wantLevel: "low", wantRec: "low"},
		{model: "gemini-4-neon", effort: "minimal", wantLevel: "low", wantRec: "low"},
		{model: "gemini-4-neon", effort: "none", wantLevel: "low", wantRec: "low"},
		{model: "gemini-4-hydrogen", effort: "max", wantLevel: "xhigh", wantRec: "xhigh"},
		{model: "gemini-4-hydrogen", effort: "xhigh", wantLevel: "xhigh", wantRec: "xhigh"},
		{model: "gemini-4-neon", effort: ""},
	}
	for accountName, newAccount := range forkGeminiRespAccounts() {
		for _, tt := range tests {
			for _, stream := range []bool{false, true} {
				name := accountName + "/" + tt.model + "/" + tt.effort
				if stream {
					name += "/stream"
				}
				t.Run(name, func(t *testing.T) {
					account := newAccount()
					body := `{"model":"` + tt.model + `","input":"hello"`
					if tt.effort != "" {
						body += `,"reasoning":{"effort":"` + tt.effort + `"}`
					}
					if stream {
						body += `,"stream":true`
					}
					body += `}`
					run := forkGeminiRespForward(t, nil, account, body, "", forkGeminiRespRespond(account, stream))
					require.NoError(t, run.err)
					require.Equal(t, http.StatusOK, run.status, run.body)
					thinking := gjson.GetBytes(run.sentBody, forkGeminiRespPrefix(account)+"generationConfig.thinkingConfig")
					require.False(t, thinking.Get("thinkingBudget").Exists(), string(run.sentBody))
					if tt.wantLevel == "" {
						require.False(t, thinking.Get("thinkingLevel").Exists(), string(run.sentBody))
					} else {
						require.Equal(t, tt.wantLevel, thinking.Get("thinkingLevel").String(), string(run.sentBody))
					}
					require.NotNil(t, run.result)
					if tt.wantRec == "" {
						require.Nil(t, run.result.ReasoningEffort)
					} else {
						require.NotNil(t, run.result.ReasoningEffort)
						require.Equal(t, tt.wantRec, *run.result.ReasoningEffort)
					}
				})
			}
		}
	}
}

const forkGeminiRespKeepaliveUpstream = ": keepalive\n\n" +
	`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]}}]}` + "\n\n" +
	": keepalive\n\n" +
	": keepalive\n\n" +
	`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}` + "\n\n"

// 保活：上游每来一行注释，客户端收到一个固定的 ": keepalive\n\n"；开关独立于 stream_keepalive_interval。
func TestGeminiResponsesFork_KeepaliveRelay(t *testing.T) {
	run := func(t *testing.T, cfg *config.Config, model, requestedModel string) *forkGeminiRespRun {
		t.Helper()
		return forkGeminiRespForward(t, cfg, forkGeminiRespAPIKeyAccount("http://gemini-go:8790"),
			`{"model":"`+model+`","input":"hello","stream":true}`, requestedModel,
			forkGeminiRespOK(forkGeminiRespKeepaliveUpstream, "text/event-stream"))
	}

	t.Run("relays three comments", func(t *testing.T) {
		r := run(t, nil, "gemini-4-neon", "")
		require.NoError(t, r.err)
		require.Equal(t, http.StatusOK, r.status)
		require.Equal(t, 3, strings.Count(r.body, ": keepalive\n\n"), r.body)
		require.NotContains(t, r.body, ": keepalive\n\nevent: response.created")
		created := strings.Index(r.body, "event: response.created")
		firstDelta := strings.Index(r.body, "event: response.output_text.delta")
		firstKeepalive := strings.Index(r.body, ": keepalive\n\n")
		require.GreaterOrEqual(t, created, 0, r.body)
		require.Greater(t, firstDelta, firstKeepalive, r.body)
		require.Greater(t, firstKeepalive, created, r.body)
		require.True(t, strings.HasPrefix(strings.TrimSpace(r.body[strings.LastIndex(r.body, "event: "):]), "event: response.completed"), r.body)
		require.Equal(t, "Hello", gjson.Get(r.body[strings.LastIndex(r.body, "data: ")+len("data: "):], "response.output.0.content.0.text").String(), r.body)
	})
	t.Run("switch off", func(t *testing.T) {
		cfg := forkGeminiRespConfig()
		cfg.Gateway.GeminiChatKeepaliveEnabled = false
		r := run(t, cfg, "gemini-4-neon", "")
		require.NoError(t, r.err)
		require.Equal(t, 0, strings.Count(r.body, ": keepalive"), r.body)
		require.Contains(t, r.body, "event: response.completed")
	})
	t.Run("stream_keepalive_interval zero does not matter", func(t *testing.T) {
		cfg := forkGeminiRespConfig()
		cfg.Gateway.StreamKeepaliveInterval = 0
		r := run(t, cfg, "gemini-4-neon", "")
		require.NoError(t, r.err)
		require.Equal(t, 3, strings.Count(r.body, ": keepalive\n\n"), r.body)
	})
}

// 生图模型：不出网、不计费、不写 Responses 状态，回 400（流式与非流式都是同一个 JSON 错误）。
func TestGeminiResponsesFork_ImageModelsRejected(t *testing.T) {
	const wantBody = `{"error":{"code":"invalid_request_error","message":"Gemini image models are not supported on /v1/responses; use /v1/images/generations or /v1beta","param":"model","type":"invalid_request_error"}}`
	tests := []struct {
		name           string
		model          string
		requestedModel string
		mapping        map[string]any
	}{
		{name: "flash image", model: "gemini-3.1-flash-image-preview"},
		{name: "pro image", model: "gemini-3-pro-image-preview"},
		{name: "named without image", model: "gemini-nano-banana-2.1"},
		{name: "channel mapped alias", model: "nano-banana-pro-preview", requestedModel: "gemini-3-pro-image-preview"},
		{name: "account mapped alias", model: "banana-pro", mapping: map[string]any{"banana-pro": "gemini-3-pro-image-preview"}},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			for _, extra := range []string{``, `,"reasoning":{"effort":"high"},"max_output_tokens":500`} {
				name := tt.name
				if stream {
					name += "/stream"
				}
				if extra != "" {
					name += "/with_options"
				}
				t.Run(name, func(t *testing.T) {
					account := forkGeminiRespAPIKeyAccount("http://gemini-go:8790")
					if tt.mapping != nil {
						account.Credentials["model_mapping"] = tt.mapping
					}
					body := `{"model":"` + tt.model + `","input":"draw a cat"` + extra
					if stream {
						body += `,"stream":true`
					}
					body += `}`
					run := forkGeminiRespForward(t, nil, account, body, tt.requestedModel, forkGeminiRespOK(forkGeminiRespJSONBody, "application/json"))
					require.Error(t, run.err)
					require.Equal(t, "Gemini image models are not supported on /v1/responses; use /v1/images/generations or /v1beta", run.err.Error())
					var failoverErr *UpstreamFailoverError
					require.NotErrorAs(t, run.err, &failoverErr)
					require.Nil(t, run.result)
					require.Equal(t, http.StatusBadRequest, run.status)
					require.JSONEq(t, wantBody, run.body)
					require.Equal(t, "application/json; charset=utf-8", run.c.Writer.Header().Get("Content-Type"))
					require.Equal(t, 0, run.upstream.calls())
					require.Empty(t, run.state.sets)
					require.Empty(t, run.state.gets)
					require.True(t, HasOpsClientBusinessLimited(run.c))
					require.False(t, run.c.GetBool(geminiChatCompatKeepaliveContextKey))
				})
			}
		}
	}

	t.Run("no cache: local state stays empty", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		upstream := &forkGeminiRespUpstream{respond: forkGeminiRespOK(forkGeminiRespJSONBody, "application/json")}
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: forkGeminiRespConfig()}
		body := `{"model":"gemini-3-pro-image-preview","input":"draw a cat","store":true}`
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", []byte(body))
		_, err := svc.ForwardAsResponses(context.Background(), c, forkGeminiRespAPIKeyAccount("http://gemini-go:8790"), []byte(body))
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Equal(t, 0, upstream.calls())
		require.Empty(t, svc.localResponsesState.entries)
	})
}

// 对照：非生图请求默认 store=true，成功后会写 Responses 状态——证明上面「没写状态」的断言不是空转。
func TestGeminiResponsesFork_TextModelStillStoresState(t *testing.T) {
	run := forkGeminiRespForward(t, nil, forkGeminiRespAPIKeyAccount("http://gemini-go:8790"),
		`{"model":"gemini-4-neon","input":"hello"}`, "", forkGeminiRespOK(forkGeminiRespJSONBody, "application/json"))
	require.NoError(t, run.err)
	require.Len(t, run.state.sets, 1)
	require.Equal(t, gjson.Get(run.body, "id").String(), run.state.sets[0])
	require.True(t, run.c.GetBool(geminiChatCompatKeepaliveContextKey))
	require.False(t, HasOpsClientBusinessLimited(run.c))
}

// 源码钉子：hook 紧跟在 anthropicReq.Stream = clientStream 之后、序列化与出网之前；
// Responses 依赖的 Gemini 4 档位 / xhigh 记录 / 保活 hook 位于两条协议共用的函数里。
func TestGeminiResponsesFork_HookPinned(t *testing.T) {
	src, err := os.ReadFile("gemini_responses_compat_service.go")
	require.NoError(t, err)
	lines := strings.Split(string(src), "\n")
	idx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "anthropicReq.Stream = clientStream" {
			require.Equal(t, -1, idx, "anthropicReq.Stream = clientStream 只应出现一次")
			idx = i
		}
	}
	require.GreaterOrEqual(t, idx, 0)
	require.Equal(t, "if geminiResponsesCompatApplyForkRequestPolicy(c, account, &responsesReq, anthropicReq) {", strings.TrimSpace(lines[idx+1]))
	require.Equal(t, `return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "model", geminiResponsesCompatImageModelMessage)`, strings.TrimSpace(lines[idx+2]))
	require.Equal(t, "}", strings.TrimSpace(lines[idx+3]))
	rest := strings.Join(lines[idx:], "\n")
	require.Less(t, strings.Index(rest, "geminiResponsesCompatApplyForkRequestPolicy("), strings.Index(rest, "json.Marshal(anthropicReq)"))
	require.Less(t, strings.Index(rest, "json.Marshal(anthropicReq)"), strings.Index(rest, "s.forwardClaudeBodyAsOpenAI("))
	require.Equal(t, 1, strings.Count(string(src), "geminiResponsesCompatApplyForkRequestPolicy("))

	callsIn := forkGeminiRespCallsByFunc(t, "gemini_responses_compat_service.go")
	require.Equal(t, 1, callsIn["ForwardAsResponses"]["geminiResponsesCompatApplyForkRequestPolicy"])

	shared := forkGeminiRespCallsByFunc(t, "gemini_chat_completions_compat_service.go")
	require.Equal(t, 1, shared["forwardClaudeBodyAsOpenAI"]["applyGeminiPlatformCompatThinkingConfig"])
	require.Equal(t, 1, shared["forwardClaudeBodyAsOpenAI"]["extractGeminiPlatformReasoningEffort"])
	require.Equal(t, 1, shared["handleOpenAIStreamingResponseFromGemini"]["newGeminiChatKeepaliveRelay"])
	require.Equal(t, 1, shared["handleOpenAIStreamingResponseFromGemini"]["keepalive.observe"])
	require.Zero(t, shared["forwardClaudeBodyAsOpenAI"]["applyGeminiCompatThinkingConfig"], "共用函数里不能退回上游的档位函数")
	require.Zero(t, shared["forwardClaudeBodyAsOpenAI"]["extractGeminiReasoningEffortFromBody"], "共用函数里不能退回上游的档位记录")
}

// forkGeminiRespCallsByFunc 返回文件里每个顶层函数体内的调用次数，键是被调用的标识符、选择子的 Sel，
// 以及接收者是标识符时的 "接收者.Sel"（如 keepalive.observe）。
func forkGeminiRespCallsByFunc(t *testing.T, file string) map[string]map[string]int {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	require.NoError(t, err)
	out := map[string]map[string]int{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		counts := map[string]int{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				counts[fun.Name]++
			case *ast.SelectorExpr:
				counts[fun.Sel.Name]++
				if x, ok := fun.X.(*ast.Ident); ok {
					counts[x.Name+"."+fun.Sel.Name]++
				}
			}
			return true
		})
		out[fn.Name.Name] = counts
	}
	return out
}

// 守卫：antigravity 的 /v1/responses 不经过二开 gemini 策略（仍写共用转换的缺省 8192、不打保活标记），
// 档位仍走上游 applyGeminiCompatThinkingConfig。
func TestGeminiResponsesFork_AntigravityUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
	body := []byte(`{"model":"gemini-3.1-pro-high","input":"hello"}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	_, err := svc.ForwardAsResponses(context.Background(), c, newAntigravityCompatAccount(AccountTypeOAuth), body, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, upstream.requestBodies, 1)
	require.Equal(t, int64(8192), gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.maxOutputTokens").Int(), string(upstream.requestBodies[0]))
	_, marked := c.Get(geminiChatCompatKeepaliveContextKey)
	require.False(t, marked)

	calls := forkGeminiRespCallsByFunc(t, "antigravity_gateway_compat.go")
	total := map[string]int{}
	for _, counts := range calls {
		for name, n := range counts {
			total[name] += n
		}
	}
	require.Positive(t, total["applyGeminiCompatThinkingConfig"])
	require.Zero(t, total["applyGeminiPlatformCompatThinkingConfig"])
	require.Zero(t, total["geminiResponsesCompatApplyForkRequestPolicy"])
}
