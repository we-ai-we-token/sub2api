//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：GeminiMessagesCompatService 转发的生图请求保持合并前的账号冷却与计量（gemini_image_request_fork.go）。
// 期望值取自合并前的判断原文，以及在合并前的提交（backup/release-before-v0.2.33）上实跑的结果。

// geminiImageRequestForkMappings 是生产上在用的客户端模型名到账号映射后名字的几种组合。
var geminiImageRequestForkMappings = map[string]string{
	"gemini-nano-banana-3":       "gemini-nano-banana-3",
	"gemini-nano-banana-2.1":     "gemini-nano-banana-2.1",
	"gemini-3-pro-image-preview": "gemini-3-pro-image-preview",
	"gemini-3.0-pro-image":       "[A.s]nano-banana-pro",
	"gemini-3.1-flash-image":     "[A.s]nano-banana2",
	"gemini-3-pro-image":         "gemini-image-pro",
}

func geminiImageRequestForkAccount() *Account {
	account := geminiPoolModeAPIKeyAccount()
	mapping := map[string]any{"gemini-4-neon": "gemini-4-neon"}
	for from, to := range geminiImageRequestForkMappings {
		mapping[from] = to
	}
	account.Credentials["model_mapping"] = mapping
	return account
}

func TestGeminiForwardsImageRequest(t *testing.T) {
	type testCase struct {
		name      string
		requested string // 渠道映射前客户端发的名字（ctxkey.Model）
		models    []string
		body      string
		want      bool
	}
	const plain = `{"contents":[{"role":"user","parts":[{"text":"draw"}]}]}`
	cases := []testCase{
		{name: "channel alias falls back to requested name", requested: "gemini-3-pro-image-preview", models: []string{"[A.s]nano-banana-pro", "[A.s]nano-banana-pro"}, body: plain, want: true},
		{name: "only the image record predicate matches", models: []string{"gemini-3-pro-image_4k"}, body: plain, want: true},
		{name: "only the upstream gate matches: nb3 variant", models: []string{"gemini-nano-banana-3-preview"}, body: plain, want: true},
		{name: "only the upstream gate matches: models/ prefix", models: []string{"models/gemini-3-pro-image"}, body: plain, want: true},
		{name: "alias asking for image modality", models: []string{"my-banana"}, body: `{"contents":[],"generationConfig":{"responseModalities":["TEXT","IMAGE"]}}`, want: true},
		{name: "alias with image config", models: []string{"my-banana"}, body: `{"contents":[],"generationConfig":{"imageConfig":{"imageSize":"4K"}}}`, want: true},
		{name: "text model", requested: "gemini-4-neon", models: []string{"gemini-4-neon", "gemini-4-neon"}, body: plain},
		{name: "text model without body", models: []string{"gemini-3.8-flash"}},
		{name: "text model talking about images", models: []string{"gemini-2.5-pro"}, body: `{"contents":[{"role":"user","parts":[{"text":"describe the image"},{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}]}`},
	}
	for from, to := range geminiImageRequestForkMappings {
		cases = append(cases, testCase{name: "production: " + from + " -> " + to, models: []string{from, to}, body: plain, want: true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newGeminiNativeTestContext(t)
			if tc.requested != "" {
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, tc.requested))
			}
			require.Equal(t, tc.want, geminiForwardsImageRequest(c, []byte(tc.body), tc.models...))
		})
	}
	require.True(t, geminiForwardsImageRequest(nil, nil, "gemini-nano-banana-3"))
	require.False(t, geminiForwardsImageRequest(&gin.Context{}, nil, "gemini-4-neon"))
}

func geminiImageRequestForkTransportErrors() map[string]error {
	wrap := func(err error) error { return &url.Error{Op: "Post", URL: "https://up.test/x", Err: err} }
	dial := func(errno syscall.Errno) error {
		return wrap(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)})
	}
	return map[string]error{
		"refused":     dial(syscall.ECONNREFUSED),
		"no_route":    dial(syscall.EHOSTUNREACH),
		"unreachable": dial(syscall.ENETUNREACH),
		"dns":         wrap(&net.DNSError{Err: "no such host", Name: "up.test", IsNotFound: true}),
		"proxy_auth":  wrap(errors.New("Proxy Authentication Required")),
		"eof":         wrap(io.ErrUnexpectedEOF),
		"reset":       wrap(&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}),
		"timeout":     wrap(errors.New("net/http: timeout awaiting response headers")),
	}
}

// preMergeGeminiTransportCooldown 是合并前 GeminiMessagesCompatService.handleUpstreamTransportError 的冷却判断：
// classifyUpstreamTransportError(err) != upstreamTransportTransient 时停 gatewayTransportErrorTempUnschedDuration。
func preMergeGeminiTransportCooldown(err error) time.Duration {
	if classifyUpstreamTransportError(err) != upstreamTransportTransient {
		return 10 * time.Minute
	}
	return 0
}

func TestGeminiImageRequestFork_TransportCooldown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newContext := func(path, body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		return c
	}
	native := func(action string, stream bool) func(*GeminiMessagesCompatService, string) error {
		return func(svc *GeminiMessagesCompatService, model string) error {
			c := newContext("/v1beta/models/"+model+":"+action, geminiTransportTestNativeBody)
			_, err := svc.ForwardNative(context.Background(), c, geminiImageRequestForkAccount(), model, action, stream, []byte(geminiTransportTestNativeBody))
			return err
		}
	}
	entries := map[string]func(*GeminiMessagesCompatService, string) error{
		"native":              native("generateContent", false),
		"native_stream":       native("streamGenerateContent", true),
		"native_count_tokens": native("countTokens", false),
		"chat": func(svc *GeminiMessagesCompatService, model string) error {
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"draw"}]}`
			_, err := svc.ForwardAsChatCompletions(context.Background(), newContext("/v1/chat/completions", body), geminiImageRequestForkAccount(), []byte(body))
			return err
		},
		"messages": func(svc *GeminiMessagesCompatService, model string) error {
			body := `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"draw"}]}`
			_, err := svc.Forward(context.Background(), newContext("/v1/messages", body), geminiImageRequestForkAccount(), []byte(body))
			return err
		},
	}

	run := func(t *testing.T, entry, model string, upstreamErr error, want time.Duration) {
		t.Helper()
		svc, httpStub, repo := newGeminiTransportErrorService(upstreamErr)
		before := time.Now()
		err := entries[entry](svc, model)
		after := time.Now()

		require.Equal(t, 1, httpStub.calls)
		if entry == "native_count_tokens" {
			require.NoError(t, err, "countTokens 用本地估算兜底")
		} else {
			requireGeminiTransportFailover(t, err)
		}
		if want == 0 {
			require.Zero(t, repo.calls)
			return
		}
		require.Equal(t, 1, repo.calls)
		require.Equal(t, geminiImageRequestForkAccount().ID, repo.lastID)
		require.WithinRange(t, repo.lastUntil, before.Add(want), after.Add(want))
		require.Equal(t, "upstream transport error (proxy/network): "+upstreamErr.Error(), repo.lastReason)
	}

	differsFromUpstream := 0
	for errName, upstreamErr := range geminiImageRequestForkTransportErrors() {
		upstream := classifyUpstreamTransportError(upstreamErr).cooldown()
		want := preMergeGeminiTransportCooldown(upstreamErr)
		if want != upstream {
			differsFromUpstream++
		}
		for entry := range entries {
			for model := range geminiImageRequestForkMappings {
				t.Run(entry+"/"+errName+"/"+model, func(t *testing.T) { run(t, entry, model, upstreamErr, want) })
			}
			t.Run(entry+"/"+errName+"/text_follows_upstream", func(t *testing.T) { run(t, entry, "gemini-4-neon", upstreamErr, upstream) })
		}
	}
	require.Positive(t, differsFromUpstream, "上游的冷却时长已与合并前相同时，这个 hook 可以删掉")
}

// forwardAndBillGeminiImageRequestFork 走一遍 ForwardNative 与 RecordUsage，返回转发结果和落库的用量。分组配了
// 搜索单价（14 美元 / 千次）和 token 价卡（输入 0.5、输出 3 美元 / 百万）。
func forwardAndBillGeminiImageRequestFork(t *testing.T, model, mode, requestBody, response string) (*ForwardResult, *UsageLog) {
	t.Helper()
	account := geminiSignalTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"my-banana": "[A.s]nano-banana-pro"}
	action, contentType := "generateContent", "application/json"
	switch mode {
	case "sse":
		action, contentType, response = "streamGenerateContent", "text/event-stream", "data: "+response+"\n\n"
	case "buffered_sse":
		account.Type = AccountTypeOAuth
		account.Credentials["project_id"] = "test-project"
		account.Credentials["access_token"] = "test-token"
		contentType, response = "text/event-stream", `data: {"response":`+response+"}\n\n"
	}
	svc := &GeminiMessagesCompatService{
		httpUpstream: &queuedHTTPUpstreamStub{responses: []*http.Response{{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {contentType}},
			Body:       io.NopCloser(strings.NewReader(response)),
		}}},
		cfg: &config.Config{}, tokenProvider: &GeminiTokenProvider{},
	}
	groupID := int64(77)
	apiKey := &APIKey{ID: 10, GroupID: &groupID, Group: &Group{
		ID: groupID, Platform: PlatformGemini, Status: StatusActive, Hydrated: true, RateMultiplier: 2.2,
		AllowImageGeneration: true, SearchPricePer1k: testPtrFloat64(14),
		ModelPricing: []ChannelModelPricing{{
			Models: []string{model}, BillingMode: BillingModeToken,
			InputPrice: testPtrFloat64(0.50 / 1_000_000), OutputPrice: testPtrFloat64(3.00 / 1_000_000),
		}},
	}}
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/"+model+":"+action, []byte(requestBody))
	c.Set("api_key", apiKey)
	result, err := svc.ForwardNative(context.Background(), c, account, model, action, mode == "sse", []byte(requestBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code)

	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	users := &openAIRecordUsageUserRepoStub{}
	gateway := newGatewayRecordUsageServiceForTest(logs, users, &openAIRecordUsageSubRepoStub{})
	gateway.resolver = NewModelPricingResolver(nil, gateway.billingService)
	require.NoError(t, gateway.RecordUsage(context.Background(), &RecordUsageInput{
		Result: result, APIKey: apiKey, User: &User{ID: 20}, Account: account,
	}))
	require.NotNil(t, logs.lastLog)
	require.InDelta(t, logs.lastLog.ActualCost, users.lastAmount, 1e-12)
	return result, logs.lastLog
}

const (
	geminiImageRequestForkPlainBody = `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"tools":[{"googleSearch":{}}]}`
	geminiImageRequestForkUsage     = `"usageMetadata":{"promptTokenCount":617,"candidatesTokenCount":3460}`
)

// 生图请求只回了文字、又带搜索元数据：合并前只按 token 收 0.0106885，上游会再加 3 次搜索的 0.042。
func TestGeminiImageRequestFork_NoSearchFee(t *testing.T) {
	const response = `{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["alpha","beta","gamma"]}}],` +
		geminiImageRequestForkUsage + `,"modelVersion":"gemini-3-pro-image"}`
	for _, tc := range []struct {
		name, model, body string
		want              float64
	}{
		{"nb3", "gemini-nano-banana-3", geminiImageRequestForkPlainBody, 0.0106885},
		{"nb2.1", "gemini-nano-banana-2.1", geminiImageRequestForkPlainBody, 0.0106885},
		{"alias_asking_for_image", "my-banana", `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{"responseModalities":["TEXT","IMAGE"]}}`, 0.0106885},
		{"text_follows_upstream", "gemini-4-neon", geminiImageRequestForkPlainBody, 0.0526885},
	} {
		for _, mode := range []string{"json", "sse", "buffered_sse"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				result, usageLog := forwardAndBillGeminiImageRequestFork(t, tc.model, mode, tc.body, response)
				require.Zero(t, result.ImageCount)
				require.InDelta(t, tc.want, usageLog.TotalCost, 1e-12)
				require.InDelta(t, tc.want*2.2, usageLog.ActualCost, 1e-12)
			})
		}
	}
}

// 上游回 200 但 JSON 不合法：合并前照样记用量，上游会记 0。
func TestGeminiImageRequestFork_InvalidJSONKeepsUsage(t *testing.T) {
	const candidates = `"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}]`
	responses := map[string]string{
		"truncated":        `{` + geminiImageRequestForkUsage + `,"candidates":[{"content":{"parts":[{"text":"abc`,
		"raw_control_char": `{` + geminiImageRequestForkUsage + `,"candidates":[{"content":{"parts":[{"text":"a` + "\x01" + `b"}]}}]}`,
		"trailing_garbage": `{` + candidates + `,` + geminiImageRequestForkUsage + `} trailing`,
		"snake_case":       `{` + candidates + `,"usage_metadata":{"prompt_token_count":617,"candidates_token_count":3460`,
	}
	for name, response := range responses {
		require.False(t, gjson.Valid(response), name)
		for _, model := range []string{"gemini-nano-banana-3", "gemini-nano-banana-2.1", "gemini-4-neon"} {
			for _, mode := range []string{"json", "sse"} {
				t.Run(name+"/"+model+"/"+mode, func(t *testing.T) {
					result, usageLog := forwardAndBillGeminiImageRequestFork(t, model, mode, geminiImageRequestForkPlainBody, response)
					require.Equal(t, ClaudeUsage{InputTokens: 617, OutputTokens: 3460}, result.Usage)
					require.InDelta(t, 0.0106885, usageLog.TotalCost, 1e-12)
				})
			}
		}
		require.Nil(t, new(geminiUsageCounters).observeEnvelope([]byte(response)), "observe 不校验之后，observeEnvelope 要自己校验")
	}
	for _, payload := range []string{"", "null", "oops", `{"candidates":[]}`} {
		require.Nil(t, extractGeminiUsage([]byte(payload)), payload)
	}
}

func TestGeminiImageRequestForkHookLines(t *testing.T) {
	for file, lines := range map[string]map[string]int{
		"gemini_upstream_transport_error.go": {
			"if cooldown := geminiTransportCooldown(ctx, classifyUpstreamTransportError(err)); cooldown > 0 {": 1,
		},
		"gemini_messages_compat_service.go": {
			"transportErr := s.handleUpstreamTransportError(withGeminiImageTransportCooldown(ctx, c, body, originalModel, mappedModel), c, account, err)":  1,
			"return nil, s.handleUpstreamTransportError(withGeminiImageTransportCooldown(ctx, c, geminiReq, originalModel, mappedModel), c, account, err)": 1,
			"s.handleUpstreamTransportError(": 2,
			"configuredGeminiGroundingPrice(getAPIKeyFromContext(c)) != nil &&\n\t\t!geminiForwardsImageRequest(c, body, originalModel, mappedModel) {": 1,
			"func (c *geminiUsageCounters) observe(data []byte) *ClaudeUsage {\n\tif len(data) == 0 {":                                                  1,
		},
		"gemini_chat_completions_compat_service.go": {
			"return nil, s.handleUpstreamTransportError(withGeminiImageTransportCooldown(ctx, c, geminiReq, originalModel, mappedModel), c, account, err)": 1,
			"s.handleUpstreamTransportError(": 1,
		},
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for line, count := range lines {
			require.Equal(t, count, strings.Count(string(src), line), "%s: %s", file, line)
		}
	}
}
