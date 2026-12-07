//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：gemini 平台分组 /v1/responses 在 handler 层的端到端行为（上游 v0.2.28 的 gemini 分支 + 二开策略）。

type forkGeminiRespHTTPUpstream struct {
	mu      sync.Mutex
	urls    []string
	headers []http.Header
	bodies  [][]byte
	respond func(idx int, req *http.Request) *http.Response
}

func (u *forkGeminiRespHTTPUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.mu.Lock()
	idx := len(u.bodies)
	u.urls = append(u.urls, req.URL.String())
	u.headers = append(u.headers, req.Header.Clone())
	u.bodies = append(u.bodies, body)
	u.mu.Unlock()
	return u.respond(idx, req), nil
}

func (u *forkGeminiRespHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func (u *forkGeminiRespHTTPUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

type forkGeminiRespUsageRepo struct {
	service.UsageLogRepository
	mu   sync.Mutex
	logs []*service.UsageLog
}

func (r *forkGeminiRespUsageRepo) Create(_ context.Context, log *service.UsageLog) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, log)
	return true, nil
}

func (r *forkGeminiRespUsageRepo) snapshot() []*service.UsageLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*service.UsageLog(nil), r.logs...)
}

type forkGeminiRespBillingRepo struct {
	service.UsageBillingRepository
	mu       sync.Mutex
	commands []*service.UsageBillingCommand
}

func (r *forkGeminiRespBillingRepo) Apply(_ context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, cmd)
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

func (r *forkGeminiRespBillingRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.commands)
}

type forkGeminiRespEnv struct {
	h               *GatewayHandler
	gatewayUpstream *forkGeminiRespHTTPUpstream // GatewayService（Anthropic 链路）的出站
	geminiUpstream  *forkGeminiRespHTTPUpstream // GeminiMessagesCompatService 的出站
	usage           *forkGeminiRespUsageRepo
	billing         *forkGeminiRespBillingRepo
	apiKey          *service.APIKey
	group           *service.Group
}

// Anthropic 链路（GatewayService.ForwardAsResponses）上游总是流式。
const forkGeminiRespAnthropicStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","usage":{"input_tokens":7,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"from anthropic"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

const forkGeminiRespGeminiOK = `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5}}`

func forkGeminiRespGeminiAccount(id int64, groupID int64, baseURL string) *service.Account {
	return &service.Account{
		ID: id, Name: "gemini-go", Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 5, Priority: 1,
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: groupID}},
		Credentials:   map[string]any{"api_key": "google-key", "base_url": baseURL},
	}
}

func newForkGeminiRespEnv(t *testing.T, group *service.Group, accounts []*service.Account, switchesGemini int) *forkGeminiRespEnv {
	t.Helper()
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.GeminiChatKeepaliveEnabled = true
	cfg.Default.RateMultiplier = 1

	env := &forkGeminiRespEnv{
		gatewayUpstream: &forkGeminiRespHTTPUpstream{respond: func(int, *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(forkGeminiRespAnthropicStream)),
			}
		}},
		geminiUpstream: &forkGeminiRespHTTPUpstream{respond: func(int, *http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(forkGeminiRespGeminiOK)),
			}
		}},
		usage:   &forkGeminiRespUsageRepo{},
		billing: &forkGeminiRespBillingRepo{},
		group:   group,
	}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: accounts}, nil, nil, nil, nil)
	gw := service.NewGatewayService(
		nil, &fakeGroupRepo{group: group}, env.usage, env.billing, nil, nil, nil, nil, cfg,
		snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, env.gatewayUpstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	geminiCompat := service.NewGeminiMessagesCompatService(nil, &fakeGroupRepo{group: group}, nil, snapshot, nil, nil, env.geminiUpstream, nil, cfg)
	billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	env.h = &GatewayHandler{
		gatewayService:           gw,
		geminiCompatService:      geminiCompat,
		billingCacheService:      billingCache,
		concurrencyHelper:        NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
		maxAccountSwitches:       5,
		maxAccountSwitchesGemini: switchesGemini,
		cfg:                      cfg,
	}
	groupID := group.ID
	env.apiKey = &service.APIKey{
		ID: 9720, UserID: 9730, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9730, Concurrency: 10, Balance: 100},
	}
	return env
}

func (e *forkGeminiRespEnv) post(body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx := context.WithValue(context.Background(), ctxkey.Group, e.group)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	c.Set(string(middleware.ContextKeyAPIKey), e.apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: e.apiKey.UserID, Concurrency: 10})
	e.h.Responses(c)
	return rec
}

func (e *forkGeminiRespEnv) waitUsage(t *testing.T, n int) []*service.UsageLog {
	t.Helper()
	require.Eventually(t, func() bool { return len(e.usage.snapshot()) >= n }, 2*time.Second, 10*time.Millisecond)
	return e.usage.snapshot()
}

func forkGeminiRespGroup(id int64, platform string, allowImage bool) *service.Group {
	return &service.Group{ID: id, Hydrated: true, Platform: platform, Status: service.StatusActive, RateMultiplier: 1, AllowImageGeneration: allowImage}
}

// gemini 分组 + gemini-go API Key 账号：走 Gemini 原生端点，用量、档位与请求档位都按 Responses 入站记录。
func TestGatewayHandlerResponsesGeminiFork_NativeRouteAndUsage(t *testing.T) {
	group := forkGeminiRespGroup(9701, service.PlatformGemini, true)
	env := newForkGeminiRespEnv(t, group, []*service.Account{forkGeminiRespGeminiAccount(9711, 9701, "http://gemini-go:8790")}, 2)

	rec := env.post(`{"model":"gemini-4-neon","input":"hello","reasoning":{"effort":"xhigh"}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "hi", gjson.Get(rec.Body.String(), "output.0.content.0.text").String(), rec.Body.String())

	require.Equal(t, 0, env.gatewayUpstream.calls(), "不能再走 Anthropic 链路")
	require.Equal(t, []string{"http://gemini-go:8790/v1beta/models/gemini-4-neon:generateContent"}, env.geminiUpstream.urls)
	require.Equal(t, "google-key", env.geminiUpstream.headers[0].Get("x-goog-api-key"))
	require.Empty(t, env.geminiUpstream.headers[0].Get("x-api-key"))
	sent := env.geminiUpstream.bodies[0]
	require.False(t, gjson.GetBytes(sent, "generationConfig.maxOutputTokens").Exists(), string(sent))
	require.Equal(t, "xhigh", gjson.GetBytes(sent, "generationConfig.thinkingConfig.thinkingLevel").String(), string(sent))
	require.False(t, gjson.GetBytes(sent, "generationConfig.thinkingConfig.thinkingBudget").Exists(), string(sent))

	logs := env.waitUsage(t, 1)
	require.Len(t, logs, 1)
	log := logs[0]
	require.Equal(t, int64(9711), log.AccountID)
	require.Equal(t, "gemini-4-neon", log.Model)
	require.Equal(t, 12, log.InputTokens)
	require.Equal(t, 5, log.OutputTokens)
	require.NotNil(t, log.InboundEndpoint)
	require.Equal(t, "/v1/responses", *log.InboundEndpoint)
	require.NotNil(t, log.UpstreamEndpoint)
	require.Equal(t, "/v1beta/models", *log.UpstreamEndpoint)
	require.NotNil(t, log.ReasoningEffort)
	require.Equal(t, "xhigh", *log.ReasoningEffort)
	require.NotNil(t, log.RequestedReasoningEffort)
	require.Equal(t, "xhigh", *log.RequestedReasoningEffort)
	require.Equal(t, 1, env.billing.count())
}

// failover：第一个账号 503、第二个账号 200 → 换号成功；gemini 分组按 maxAccountSwitchesGemini 计。
func TestGatewayHandlerResponsesGeminiFork_Failover(t *testing.T) {
	newEnv := func(t *testing.T, switchesGemini int) *forkGeminiRespEnv {
		group := forkGeminiRespGroup(9702, service.PlatformGemini, true)
		env := newForkGeminiRespEnv(t, group, []*service.Account{
			forkGeminiRespGeminiAccount(9712, 9702, "http://gemini-a:8790"),
			forkGeminiRespGeminiAccount(9713, 9702, "http://gemini-b:8790"),
		}, switchesGemini)
		env.geminiUpstream.respond = func(idx int, _ *http.Request) *http.Response {
			if idx == 0 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"message":"overloaded","status":"UNAVAILABLE"}}`)),
				}
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(forkGeminiRespGeminiOK)),
			}
		}
		return env
	}

	t.Run("switch to second account", func(t *testing.T) {
		env := newEnv(t, 2)
		rec := env.post(`{"model":"gemini-4-neon","input":"hello"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, 2, env.geminiUpstream.calls())
		hosts := []string{env.geminiUpstream.urls[0], env.geminiUpstream.urls[1]}
		require.NotEqual(t, hosts[0], hosts[1], "第二次必须换号")
		logs := env.waitUsage(t, 1)
		require.Len(t, logs, 1)
		wantAccount := int64(9713)
		if strings.Contains(hosts[1], "gemini-a") {
			wantAccount = 9712
		}
		require.Equal(t, wantAccount, logs[0].AccountID)
		require.Equal(t, 0, env.gatewayUpstream.calls())
	})
	t.Run("gemini switch budget zero", func(t *testing.T) {
		env := newEnv(t, 0)
		rec := env.post(`{"model":"gemini-4-neon","input":"hello"}`)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"error":{"code":"server_error","message":"All available accounts exhausted"}}`, rec.Body.String())
		require.Equal(t, 1, env.geminiUpstream.calls())
		require.Empty(t, env.usage.snapshot())
		require.Equal(t, 0, env.billing.count())
	})
}

// 生图模型：分组允许生图时由二开策略回 400；分组不允许生图时仍由上游门禁回 400。都不出网、不计费。
func TestGatewayHandlerResponsesGeminiFork_ImageModels(t *testing.T) {
	const forkMessage = "Gemini image models are not supported on /v1/responses; use /v1/images/generations or /v1beta"
	for _, stream := range []bool{false, true} {
		for _, model := range []string{"gemini-3.1-flash-image-preview", "gemini-nano-banana-2.1"} {
			name := model
			if stream {
				name += "/stream"
			}
			t.Run("allowed group/"+name, func(t *testing.T) {
				group := forkGeminiRespGroup(9703, service.PlatformGemini, true)
				env := newForkGeminiRespEnv(t, group, []*service.Account{forkGeminiRespGeminiAccount(9714, 9703, "http://gemini-go:8790")}, 2)
				body := `{"model":"` + model + `","input":"draw a cat"`
				if stream {
					body += `,"stream":true`
				}
				rec := env.post(body + `}`)
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.JSONEq(t, `{"error":{"code":"invalid_request_error","message":"`+forkMessage+`","param":"model","type":"invalid_request_error"}}`, rec.Body.String())
				require.Equal(t, 0, env.geminiUpstream.calls())
				require.Equal(t, 0, env.gatewayUpstream.calls())
				time.Sleep(50 * time.Millisecond)
				require.Empty(t, env.usage.snapshot())
				require.Equal(t, 0, env.billing.count())
			})
			t.Run("image disabled group/"+name, func(t *testing.T) {
				group := forkGeminiRespGroup(9704, service.PlatformGemini, false)
				env := newForkGeminiRespEnv(t, group, []*service.Account{forkGeminiRespGeminiAccount(9715, 9704, "http://gemini-go:8790")}, 2)
				body := `{"model":"` + model + `","input":"draw a cat"`
				if stream {
					body += `,"stream":true`
				}
				rec := env.post(body + `}`)
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.JSONEq(t, `{"error":{"code":"invalid_request_error","message":"`+service.ImageGenerationPermissionMessage()+`"}}`, rec.Body.String())
				require.Equal(t, 0, env.geminiUpstream.calls())
				require.Equal(t, 0, env.gatewayUpstream.calls())
				require.Empty(t, env.usage.snapshot())
			})
		}
	}
}

// 守卫：anthropic 分组照旧走 Anthropic 链路（<base>/v1/messages + x-api-key），不经过 gemini 兼容服务。
func TestGatewayHandlerResponsesGeminiFork_AnthropicGroupUnchanged(t *testing.T) {
	group := forkGeminiRespGroup(9705, service.PlatformAnthropic, true)
	account := &service.Account{
		ID: 9716, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 5,
		AccountGroups: []service.AccountGroup{{AccountID: 9716, GroupID: 9705}},
		Credentials:   map[string]any{"api_key": "anthropic-key", "base_url": "https://relay.example.com"},
	}
	env := newForkGeminiRespEnv(t, group, []*service.Account{account}, 2)
	rec := env.post(`{"model":"claude-sonnet-4.5","input":"hello"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 0, env.geminiUpstream.calls())
	require.Equal(t, []string{"https://relay.example.com/v1/messages?beta=true"}, env.gatewayUpstream.urls)
	require.Equal(t, "anthropic-key", env.gatewayUpstream.headers[0].Get("x-api-key"))
	require.Equal(t, int64(8192), gjson.GetBytes(env.gatewayUpstream.bodies[0], "max_tokens").Int(), string(env.gatewayUpstream.bodies[0]))
	require.Equal(t, "from anthropic", gjson.Get(rec.Body.String(), "output.0.content.0.text").String(), rec.Body.String())
}
