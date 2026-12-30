package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：GPT-6.2 / 6.3 的默认提示词由上游注入到 input 开头的 developer 消息（applyCacheableCodexDefault），
// 顶层 instructions 恒为空。这里走真实的 Forward / ForwardAsChatCompletions + RecordUsage，
// 钉住「我方注入的那一段既从客户端 usage 里隐藏、也从计费里扣掉，且只扣一次；客户端自己写的一个 token 都不动」。

const (
	forkSynthInput  = 9000
	forkSynthCached = 8000
	forkSynthOutput = 7
)

type forkSynthSettingRepo struct {
	SettingRepository
	values map[string]string
}

func (r *forkSynthSettingRepo) GetValue(_ context.Context, key string) (string, error) {
	if v, ok := r.values[key]; ok {
		return v, nil
	}
	return "", ErrSettingNotFound
}

func (r *forkSynthSettingRepo) Get(ctx context.Context, key string) (*Setting, error) {
	v, err := r.GetValue(ctx, key)
	if err != nil {
		return nil, err
	}
	return &Setting{Key: key, Value: v}, nil
}

func (r *forkSynthSettingRepo) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := r.values[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func (r *forkSynthSettingRepo) GetAll(context.Context) (map[string]string, error) {
	return r.values, nil
}

func forkSynthCompletedEvent(model string) string {
	return `{"type":"response.completed","response":{"id":"resp_synth","object":"response","status":"completed","model":"` + model + `",` +
		`"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello"}]}],` +
		`"usage":{"input_tokens":9000,"input_tokens_details":{"cached_tokens":8000},"output_tokens":7,"total_tokens":9007}}}`
}

func forkSynthOKResponse(model string) *http.Response {
	sse := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_synth","object":"response","status":"in_progress","model":"` + model + `","output":[]}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_1","delta":"hello"}` + "\n\n" +
		"event: response.completed\n" +
		"data: " + forkSynthCompletedEvent(model) + "\n\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}
}

func forkSynthErrorResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func forkSynthOAuthAccount() *Account {
	return &Account{
		ID: 1, Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acc"}, Extra: map[string]any{},
	}
}

func forkSynthAPIKeyAccount() *Account {
	return &Account{
		ID: 2, Name: "relay", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-x", "base_url": "https://relay.example.com/v1"},
		Extra:       map[string]any{"openai_responses_supported": true},
	}
}

type forkSynthEnv struct {
	svc      *OpenAIGatewayService
	upstream *httpUpstreamRecorder
	usage    *openAIRecordUsageLogRepoStub
}

func newForkSynthEnv(hidden bool, responses ...*http.Response) *forkSynthEnv {
	env := &forkSynthEnv{upstream: &httpUpstreamRecorder{responses: responses}, usage: &openAIRecordUsageLogRepoStub{inserted: true}}
	env.svc = newOpenAIRecordUsageServiceForTest(env.usage, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	env.svc.cfg.Default.RateMultiplier = 1
	env.svc.httpUpstream = env.upstream
	values := map[string]string{}
	if hidden {
		values[SettingKeyOpenAISynthCacheHidden] = "true"
	}
	env.svc.settingService = NewSettingService(&forkSynthSettingRepo{values: values}, env.svc.cfg)
	return env
}

func forkSynthContext(path, body string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec
}

func (e *forkSynthEnv) forward(c *gin.Context, account *Account, body string) (*OpenAIForwardResult, error) {
	switch c.Request.URL.Path {
	case "/v1/chat/completions":
		return e.svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body), "", "")
	case "/v1/messages":
		return e.svc.ForwardAsAnthropic(context.Background(), c, account, []byte(body), "", "")
	default:
		return e.svc.Forward(context.Background(), c, account, []byte(body))
	}
}

func (e *forkSynthEnv) record(t *testing.T, account *Account, result *OpenAIForwardResult) *UsageLog {
	t.Helper()
	require.NoError(t, e.svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: result, APIKey: &APIKey{ID: 10}, User: &User{ID: 20}, Account: account,
	}))
	require.NotNil(t, e.usage.lastLog)
	return e.usage.lastLog
}

// forkSynthClientUsage 取客户端最终看到的 usage，统一成 (输入, 缓存, 总数)；流式取最后一个带 usage 的事件。
func forkSynthClientUsage(t *testing.T, body string) (input, cached, total int64) {
	t.Helper()
	payloads := []string{body}
	if strings.Contains(body, "data: ") {
		payloads = nil
		for _, line := range strings.Split(body, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok && gjson.Valid(data) {
				payloads = append(payloads, data)
			}
		}
	}
	for i := len(payloads) - 1; i >= 0; i-- {
		for _, path := range []string{"response.usage", "usage"} {
			usage := gjson.Get(payloads[i], path)
			if !usage.IsObject() {
				continue
			}
			if usage.Get("prompt_tokens").Exists() {
				return usage.Get("prompt_tokens").Int(), usage.Get("prompt_tokens_details.cached_tokens").Int(), usage.Get("total_tokens").Int()
			}
			return usage.Get("input_tokens").Int(), usage.Get("input_tokens_details.cached_tokens").Int(), usage.Get("total_tokens").Int()
		}
	}
	t.Fatalf("客户端响应里没有 usage：%s", body)
	return 0, 0, 0
}

// forkSynthDeveloperTexts 返回出站请求体里全部 developer 消息的文本。
func forkSynthDeveloperTexts(body []byte) []string {
	var out []string
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("role").String() == "developer" {
			out = append(out, item.Get("content.0.text").String())
		}
	}
	return out
}

func forkSynthJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// requireForkSynthDeducted 断言：客户端看到的、记账用的都少了 n，而且只少了一次。
func requireForkSynthDeducted(t *testing.T, n int, clientBody string, log *UsageLog) {
	t.Helper()
	input, cached, total := forkSynthClientUsage(t, clientBody)
	require.EqualValues(t, forkSynthInput-n, input, "客户端输入 token")
	require.EqualValues(t, forkSynthCached-n, cached, "客户端缓存 token")
	require.EqualValues(t, forkSynthInput-n+forkSynthOutput, total, "客户端总 token")
	require.Equal(t, forkSynthInput-forkSynthCached, log.InputTokens, "记账的非缓存输入不该变")
	require.Equal(t, forkSynthCached-n, log.CacheReadTokens, "记账的缓存 token")
}

func requireForkSynthUntouched(t *testing.T, clientBody string, result *OpenAIForwardResult, log *UsageLog) {
	t.Helper()
	require.Zero(t, result.SynthInstructionsTokens)
	requireForkSynthDeducted(t, 0, clientBody, log)
}

var forkSynthDeveloperPrefixModels = []string{"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra"}

// 6.2 / 6.3 且客户端没带 instructions：/v1/responses 与 chat 入口（Responses 形状），流式和非流式都隐藏并扣减。
func TestOpenAISynthDeveloperPrefix_HiddenAndDeducted(t *testing.T) {
	inputs := map[string]string{
		"字符串 input":     `"hi"`,
		"数组 input":      `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`,
		"开头有配置项的 input": `[{"type":"configuration_update","reasoning":{"effort":"low"}},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`,
	}
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		for _, model := range forkSynthDeveloperPrefixModels {
			for inputName, input := range inputs {
				for _, stream := range []string{"true", "false"} {
					t.Run(path+"/"+model+"/"+inputName+"/stream="+stream, func(t *testing.T) {
						env := newForkSynthEnv(true, forkSynthOKResponse(model))
						account := forkSynthOAuthAccount()
						body := `{"model":"` + model + `","stream":` + stream + `,"input":` + input + `}`
						c, rec := forkSynthContext(path, body)
						result, err := env.forward(c, account, body)
						require.NoError(t, err)

						require.Len(t, env.upstream.bodies, 1)
						sent := env.upstream.bodies[0]
						require.Empty(t, gjson.GetBytes(sent, "instructions").String())
						prompts := forkSynthDeveloperTexts(sent)
						require.Len(t, prompts, 1, "默认提示词应当只注入一份")
						n := countOpenAISynthInstructionsTokens(model, prompts[0])
						require.Greater(t, n, 1000, "应当是整份默认提示词")

						require.Equal(t, n, result.SynthInstructionsTokens)
						requireForkSynthDeducted(t, n, rec.Body.String(), env.record(t, account, result))
					})
				}
			}
		}
	}
}

// 不是我方注入的一律不动。「同文」那条专门防止有人改回按文本识别：客户端自己发来同一段提示词，照样是它自己的内容。
func TestOpenAISynthDeveloperPrefix_ClientContentUntouched(t *testing.T) {
	user := map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "hi"}}}
	message := func(role, text string) map[string]any {
		return map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": "input_text", "text": text}}}
	}
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		for _, model := range forkSynthDeveloperPrefixModels {
			for _, stream := range []bool{true, false} {
				cases := []struct {
					name    string
					hidden  bool
					account *Account
					body    map[string]any
				}{
					{"自带 developer 消息", true, forkSynthOAuthAccount(), map[string]any{"input": []any{message("developer", "be brief"), user}}},
					{"自带同文 developer 消息", true, forkSynthOAuthAccount(), map[string]any{"input": []any{message("developer", defaultCodexSynthInstructions(model)), user}}},
					{"自带同文 developer 消息且 instructions 为空串", true, forkSynthOAuthAccount(), map[string]any{"instructions": "", "input": []any{message("developer", defaultCodexSynthInstructions(model)), user}}},
					{"自带 system 消息", true, forkSynthOAuthAccount(), map[string]any{"input": []any{message("system", "be brief"), user}}},
					{"自带 instructions", true, forkSynthOAuthAccount(), map[string]any{"instructions": "be brief", "input": []any{user}}},
					{"开关关闭", false, forkSynthOAuthAccount(), map[string]any{"input": []any{user}}},
					{"API Key 账号", true, forkSynthAPIKeyAccount(), map[string]any{"input": []any{user}}},
				}
				for _, tc := range cases {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%v", path, model, tc.name, stream), func(t *testing.T) {
						env := newForkSynthEnv(tc.hidden, forkSynthOKResponse(model))
						tc.body["model"], tc.body["stream"] = model, stream
						body := forkSynthJSON(t, tc.body)
						c, rec := forkSynthContext(path, body)
						result, err := env.forward(c, tc.account, body)
						require.NoError(t, err)
						requireForkSynthUntouched(t, rec.Body.String(), result, env.record(t, tc.account, result))
					})
				}
			}
		}
	}
}

// /v1/messages 不注入默认提示词，也就没有可扣的。
func TestOpenAISynthDeveloperPrefix_MessagesNotInjected(t *testing.T) {
	for _, model := range forkSynthDeveloperPrefixModels {
		env := newForkSynthEnv(true, forkSynthOKResponse(model))
		account := forkSynthOAuthAccount()
		body := `{"model":"` + model + `","stream":false,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
		c, rec := forkSynthContext("/v1/messages", body)
		result, err := env.forward(c, account, body)
		require.NoError(t, err)
		require.NotContains(t, string(env.upstream.bodies[0]), forkSynthJSON(t, defaultCodexSynthInstructions(model)))
		require.Zero(t, result.SynthInstructionsTokens)
		require.EqualValues(t, forkSynthCached, gjson.Get(rec.Body.String(), "usage.cache_read_input_tokens").Int())
		require.Equal(t, forkSynthCached, env.record(t, account, result).CacheReadTokens)
	}
}

// 老模型、以及 6.2 的 compact 请求仍注入到 instructions，口径不变。
func TestOpenAISynthInstructions_LegacyInjectionUnchanged(t *testing.T) {
	for _, tc := range []struct{ path, model string }{
		{"/v1/responses", "gpt-5.2"},
		{"/v1/responses", "gpt-6.1-sol"},
		{"/v1/chat/completions", "gpt-5.2"},
		{"/v1/chat/completions", "gpt-6.1-sol"},
		{"/v1/responses/compact", "gpt-5.2"},
		{"/v1/responses/compact", "gpt-6.2-sol"},
	} {
		t.Run(tc.path+"/"+tc.model, func(t *testing.T) {
			env := newForkSynthEnv(true, forkSynthOKResponse(tc.model))
			account := forkSynthOAuthAccount()
			body := `{"model":"` + tc.model + `","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
			c, rec := forkSynthContext(tc.path, body)
			result, err := env.forward(c, account, body)
			require.NoError(t, err)

			sent := env.upstream.bodies[0]
			require.Empty(t, forkSynthDeveloperTexts(sent))
			n := countOpenAISynthInstructionsTokens(tc.model, gjson.GetBytes(sent, "instructions").String())
			require.Greater(t, n, 1000)
			require.Equal(t, n, result.SynthInstructionsTokens)
			requireForkSynthDeducted(t, n, rec.Body.String(), env.record(t, account, result))
		})
	}
}

// 同一个账号重试（Forward 内部剥掉密文重发、handler 层整次重来）都只扣一次，出站也始终只有一份提示词。
func TestOpenAISynthDeveloperPrefix_SameAccountRetryDeductsOnce(t *testing.T) {
	const model = "gpt-6.2-astra"
	body := `{"model":"` + model + `","stream":true,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ENC"},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"again"}]}]}`
	check := func(t *testing.T, env *forkSynthEnv, account *Account, result *OpenAIForwardResult, clientBody string) {
		t.Helper()
		require.Len(t, env.upstream.bodies, 2)
		n := 0
		for _, sent := range env.upstream.bodies {
			prompts := forkSynthDeveloperTexts(sent)
			require.Len(t, prompts, 1)
			n = countOpenAISynthInstructionsTokens(model, prompts[0])
		}
		require.Greater(t, n, 1000)
		require.Equal(t, n, result.SynthInstructionsTokens)
		requireForkSynthDeducted(t, n, clientBody, env.record(t, account, result))
	}

	t.Run("Forward 内部重试", func(t *testing.T) {
		env := newForkSynthEnv(true,
			forkSynthErrorResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","type":"invalid_request_error","message":"The encrypted content could not be verified."}}`),
			forkSynthOKResponse(model))
		account := forkSynthOAuthAccount()
		c, rec := forkSynthContext("/v1/responses", body)
		result, err := env.forward(c, account, body)
		require.NoError(t, err)
		check(t, env, account, result, rec.Body.String())
	})

	t.Run("handler 层同号重来", func(t *testing.T) {
		env := newForkSynthEnv(true,
			forkSynthErrorResponse(http.StatusInternalServerError, `{"error":{"type":"server_error","message":"boom"}}`),
			forkSynthOKResponse(model))
		account := forkSynthOAuthAccount()
		c, rec := forkSynthContext("/v1/responses", body)
		_, err := env.forward(c, account, body)
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.Zero(t, rec.Body.Len())
		result, err := env.forward(c, account, body)
		require.NoError(t, err)
		check(t, env, account, result, rec.Body.String())
	})
}

// WS 出站：与老模型同口径，扣减落在 RecordUsage 上。
func TestOpenAISynthDeveloperPrefix_WSv2OutboundDeducted(t *testing.T) {
	for _, model := range []string{"gpt-5.2", "gpt-6.2-sol", "gpt-6.3-astra"} {
		t.Run(model, func(t *testing.T) {
			env := newForkSynthEnv(true)
			ws := &env.svc.cfg.Gateway.OpenAIWS
			ws.Enabled, ws.OAuthEnabled, ws.ResponsesWebsocketsV2 = true, true, true
			ws.MaxConnsPerAccount, ws.MaxIdlePerAccount = 1, 1
			conn := &openAIWSCaptureConn{events: [][]byte{[]byte(forkSynthCompletedEvent(model))}}
			env.svc.openaiWSPool = newOpenAIWSConnPool(env.svc.cfg)
			env.svc.openaiWSPool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
			env.svc.openaiWSResolver = NewOpenAIWSProtocolResolver(env.svc.cfg)
			env.svc.cache = &stubGatewayCache{}
			account := forkSynthOAuthAccount()
			account.Extra["responses_websockets_v2_enabled"] = true

			body := `{"model":"` + model + `","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
			c, _ := forkSynthContext("/v1/responses", body)
			result, err := env.forward(c, account, body)
			require.NoError(t, err)
			require.True(t, result.OpenAIWSMode, "应当走 WS 出站")
			require.Empty(t, env.upstream.bodies, "不该回退 HTTP")

			sent := []byte(requestToJSONString(conn.lastWrite))
			prompt := gjson.GetBytes(sent, "instructions").String()
			if usesCacheableCodexDeveloperPrefix(model) {
				require.Empty(t, prompt)
				prompt = strings.Join(forkSynthDeveloperTexts(sent), "")
			}
			n := countOpenAISynthInstructionsTokens(model, prompt)
			require.Greater(t, n, 1000)
			require.Equal(t, n, result.SynthInstructionsTokens)
			require.Equal(t, forkSynthCached-n, env.record(t, account, result).CacheReadTokens)
		})
	}
}

// 注入信号只看上游函数有没有往 input 里插入：它的返回值只表示「请求体改过」，补一个空 instructions 也是 true。
func TestApplyCacheableCodexDefaultNotingSynth(t *testing.T) {
	const model = "gpt-6.3-astra"
	user := map[string]any{"type": "message", "role": "user", "content": "hi"}
	for _, tc := range []struct {
		name     string
		body     map[string]any
		injected bool
	}{
		{"字符串", map[string]any{"input": "hi"}, true},
		{"用户消息开头", map[string]any{"input": []any{user}}, true},
		{"工具声明之后", map[string]any{"input": []any{map[string]any{"type": "additional_tools"}, user}}, true},
		{"developer 开头", map[string]any{"input": []any{map[string]any{"role": "developer", "content": "x"}, user}}, false},
		{"空白字符串", map[string]any{"input": "  "}, false},
		{"没有 input", map[string]any{}, false},
		{"续链", map[string]any{"previous_response_id": "resp_1", "input": []any{user}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			require.True(t, applyCacheableCodexDefaultNotingSynth(tc.body, model, &got), "缺 instructions 时上游总会补空串并返回 true")
			if tc.injected {
				require.Equal(t, defaultCodexSynthInstructions(model), got)
			} else {
				require.Empty(t, got)
			}
		})
	}
}
