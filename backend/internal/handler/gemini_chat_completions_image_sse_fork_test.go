//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开：gemini 平台 /v1/chat/completions 流式请求生图模型时，排队心跳和流内错误的写法保持合并前
// （service/gemini_chat_completions_image_sse_fork.go）。image 的期望字节是在合并前的提交
// （backup/release-before-v0.2.33）上跑这份用例得到的，照抄钉死；text 是上游 v0.2.33 的写法。

// geminiChatImageSSEForkSlots 是并发槽位的桩。模式为空时立即放行；其余第一次都抢不到，等客户端收到新的心跳之后，
// granted 放行、failed 报错、busy 一直不放行。
type geminiChatImageSSEForkSlots struct {
	fakeConcurrencyCache
	rec           *httptest.ResponseRecorder
	user, account geminiChatImageSSEForkSlot
}

type geminiChatImageSSEForkSlot struct {
	mode    string
	tried   bool
	written int // 第一次抢的时候响应已经写了多少字节
}

func (slot *geminiChatImageSSEForkSlot) acquire(rec *httptest.ResponseRecorder) (bool, error) {
	if slot.mode == "" {
		return true, nil
	}
	if !slot.tried {
		slot.tried, slot.written = true, rec.Body.Len()
	}
	if slot.mode == "busy" || rec.Body.Len() == slot.written {
		return false, nil
	}
	if slot.mode == "failed" {
		return false, errors.New("redis: connection pool timeout")
	}
	return true, nil
}

func (s *geminiChatImageSSEForkSlots) AcquireUserSlot(context.Context, int64, int, string) (bool, error) {
	return s.user.acquire(s.rec)
}

func (s *geminiChatImageSSEForkSlots) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	return s.account.acquire(s.rec)
}

type geminiChatImageSSEForkCase struct {
	name          string
	user, account string // 槽位模式
	noAccount     bool
	noBalance     bool
	blockMessage  string // 选号之后的内容审核用这条文案拦截
	upstream      func() *http.Response
	image, text   string // 心跳之后的全部字节，MODEL 代表请求的模型名
}

func geminiChatImageSSEForkResponse(status int, contentType string, body io.Reader) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(body)}
}

// serveGeminiChatImageSSEFork 走一遍真实的 GatewayHandler.ChatCompletions（gemini 分组、流式），返回客户端收到的字节，
// 只把随机的 id 和 created 归一。
func serveGeminiChatImageSSEFork(t *testing.T, tc geminiChatImageSSEForkCase, model string) string {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 5 * time.Second
	if tc.account == "busy" {
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 200 * time.Millisecond
	}
	group := forkGeminiRespGroup(9741, service.PlatformGemini, true)
	accounts := []*service.Account{forkGeminiRespGeminiAccount(9742, group.ID, "https://gemini.test")}
	if tc.noAccount {
		accounts = nil
	}
	balance := 100.0
	if tc.noBalance {
		balance = 0
	}
	upstream := &forkGeminiRespHTTPUpstream{respond: func(int, *http.Request) *http.Response { return tc.upstream() }}

	rec := httptest.NewRecorder()
	slots := service.NewConcurrencyService(&geminiChatImageSSEForkSlots{
		rec: rec, user: geminiChatImageSSEForkSlot{mode: tc.user}, account: geminiChatImageSSEForkSlot{mode: tc.account},
	})
	groups := &fakeGroupRepo{group: group}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: accounts}, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(newHandlerInflightCache(balance), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := &GatewayHandler{
		gatewayService: service.NewGatewayService(
			nil, groups, &forkGeminiRespUsageRepo{}, &forkGeminiRespBillingRepo{}, nil, nil, nil, nil, cfg,
			snapshot, slots, service.NewBillingService(cfg, nil), nil, billing, nil, nil,
			&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		),
		geminiCompatService:      service.NewGeminiMessagesCompatService(nil, groups, nil, snapshot, nil, nil, upstream, nil, cfg),
		billingCacheService:      billing,
		concurrencyHelper:        NewConcurrencyHelper(slots, SSEPingFormatClaude, 5*time.Millisecond),
		maxAccountSwitchesGemini: 3,
		cfg:                      cfg,
	}
	if tc.blockMessage != "" {
		moderation, err := json.Marshal(map[string]any{
			"enabled": true, "mode": "pre_block", "all_groups": true, "api_keys": []string{"sk-mod"},
			"excluded_account_ids": []int64{1}, "blocked_keywords": []string{"a cat"}, "block_message": tc.blockMessage,
		})
		require.NoError(t, err)
		h.contentModerationService = service.NewContentModerationService(&contentModerationHandlerSettingRepo{values: map[string]string{
			service.SettingKeyRiskControlEnabled:      "true",
			service.SettingKeyContentModerationConfig: string(moderation),
		}}, &contentModerationHandlerTestRepo{}, nil, nil, nil, nil, nil, nil)
	}
	apiKey := &service.APIKey{
		ID: 9743, UserID: 9744, GroupID: &group.ID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9744, Concurrency: 10, Balance: balance},
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})
	}, OpsErrorLoggerMiddleware(nil))
	router.POST("/v1/chat/completions", h.ChatCompletions)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"draw a cat"}]}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group)))

	require.Equal(t, http.StatusOK, rec.Code, "心跳或流的第一个分片已按 200 提交")
	require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
	body := regexp.MustCompile(`"id":"msg_[^"]*"`).ReplaceAllString(rec.Body.String(), `"id":"ID"`)
	return regexp.MustCompile(`"created":\d+`).ReplaceAllString(body, `"created":0`)
}

func TestGeminiChatImageSSEFork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		chunk     = `data: {"id":"ID","object":"chat.completion.chunk","created":0,"model":"MODEL","choices":[{"index":0,`
		roleChunk = chunk + `"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n"
		okStream  = roleChunk + chunk + `"delta":{"content":"a cat"},"finish_reason":null}]}` + "\n\n" +
			chunk + `"delta":{"content":""},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
		noAccounts = `"No available accounts: no available accounts supporting model: MODEL (total=0 eligible=0 excluded=0 unschedulable=0 platform_filtered=0 model_unsupported=0 model_rate_limited=0 profit_threshold=0 profit_invalid_account_rate=0)"`

		// 合并前上游 4xx 的 JSON 后面还跟着这一帧，流中途断开也是它
		legacyFailed = `data: {"type":"error","error":{"type":"upstream_error","message":"Upstream request failed"}}` + "\n\n"
	)
	ok := func() *http.Response {
		return geminiChatImageSSEForkResponse(http.StatusOK, "text/event-stream", strings.NewReader(
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"a cat"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":3}}`+"\n\n"))
	}
	broken := func() *http.Response {
		return geminiChatImageSSEForkResponse(http.StatusOK, "text/event-stream", iotest.ErrReader(io.ErrUnexpectedEOF))
	}
	failing := func(status int, message string) func() *http.Response {
		return func() *http.Response {
			return geminiChatImageSSEForkResponse(status, "application/json", strings.NewReader(`{"error":{"message":"`+message+`"}}`))
		}
	}

	for _, tc := range []geminiChatImageSSEForkCase{
		// 1. 心跳的写法：用户槽位、账号槽位
		{name: "user_slot_wait", user: "granted", upstream: ok, image: okStream, text: okStream},
		{name: "account_slot_wait", account: "granted", upstream: ok, image: okStream, text: okStream},

		// 2. 流内错误帧的写法
		{name: "user_slot_failed", user: "failed",
			image: `data: {"type":"error","error":{"type":"api_error","message":"Service temporarily unavailable, please retry later"}}` + "\n\n",
			text:  "event: error\n" + `data: {"type":"error","error":{"type":"api_error","message":"Service temporarily unavailable, please retry later"}}` + "\n\n"},
		{name: "account_slot_timeout", account: "busy",
			image: `data: {"type":"error","error":{"type":"rate_limit_error","code":"gateway_concurrency_limit","message":"Concurrency limit exceeded for account, please retry later"}}` + "\n\n",
			text:  "event: error\n" + `data: {"type":"error","error":{"type":"rate_limit_error","code":"gateway_concurrency_limit","message":"Concurrency limit exceeded for account, please retry later"}}` + "\n\n"},
		{name: "blocked_after_selection", user: "granted", blockMessage: "\x1b[31m拦截\u00a0\u200b\u2028<b>\"猫\"</b> & 重试",
			image: `data: {"type":"error","error":{"type":"content_policy_violation","code":"content_policy_violation","message":"\x1b[31m拦截\u00a0\u200b\u2028<b>\"猫\"</b> & 重试"}}` + "\n\n",
			text:  "event: error\n" + `data: {"type":"error","error":{"type":"content_policy_violation","code":"content_policy_violation","message":"\u001b[31m拦截` + "\u00a0\u200b" + `\u2028<b>\"猫\"</b> & 重试"}}` + "\n\n"},
		{name: "upstream_stream_broken", upstream: broken, image: roleChunk + legacyFailed, text: roleChunk + "event: error\n" + legacyFailed},

		// 3. 只发过心跳、之后换号耗尽
		{name: "failover_exhausted", user: "granted", upstream: failing(http.StatusInternalServerError, "boom"),
			image: "",
			text:  "event: error\n" + `data: {"type":"error","error":{"type":"server_error","message":"All available accounts exhausted"}}` + "\n\n"},

		// 4. 发过心跳之后的错误
		{name: "insufficient_balance", user: "granted", noBalance: true,
			image: `{"error":{"message":"insufficient balance","type":"billing_error"}}`,
			text:  "event: error\n" + `data: {"type":"error","error":{"type":"billing_error","message":"insufficient balance"}}` + "\n\n"},
		{name: "no_account", user: "granted", noAccount: true,
			image: `{"error":{"message":` + noAccounts + `,"type":"api_error"}}`,
			text:  "event: error\n" + `data: {"type":"error","error":{"type":"api_error","message":` + noAccounts + `}}` + "\n\n"},
		{name: "upstream_400", user: "granted", upstream: failing(http.StatusBadRequest, "bad aspectRatio"),
			image: `{"error":{"message":"bad aspectRatio","type":"invalid_request_error"}}` + legacyFailed,
			text:  `data: {"error":{"message":"bad aspectRatio","type":"invalid_request_error"}}` + "\n\n"},
	} {
		for _, side := range []struct{ name, model, ping, want string }{
			{"image", "gemini-nano-banana-3", "data: {\"type\": \"ping\"}\n\n", tc.image},
			{"text", "gemini-2.5-pro", ":\n\n", tc.text},
		} {
			t.Run(tc.name+"/"+side.name, func(t *testing.T) {
				body := serveGeminiChatImageSSEFork(t, tc, side.model)
				if tc.user != "" || tc.account != "" {
					require.True(t, strings.HasPrefix(body, side.ping), body)
					for strings.HasPrefix(body, side.ping) { // 心跳的次数取决于调度
						body = strings.TrimPrefix(body, side.ping)
					}
				}
				require.Equal(t, strings.ReplaceAll(side.want, "MODEL", side.model), body)
			})
		}
	}
}

func TestGeminiChatImageSSEForkHookLines(t *testing.T) {
	for file, lines := range map[string][]string{
		"gateway_handler_chat_completions.go": {
			"service.MarkGeminiChatLegacyImageSSE(c, effectiveAPIKeyPlatform(c, apiKey), reqModel, channelMapping.MappedModel)",
			"if !service.GeminiChatLegacyImageSSE(c) && securityAuditStreamCommitted(c) {",
			"if streamStarted && !service.GeminiChatLegacyImageSSE(c) {",
			"keepaliveOnly := !service.GeminiChatLegacyImageSSE(c) && c.Writer.Written() && ",
		},
		"gateway_helper.go":  {"if configured != SSEPingFormatClaude || service.GeminiChatLegacyImageSSE(c) {"},
		"gateway_handler.go": {"if err := writeGatewayStreamErrorEvent(c, errType, code, message, errorData); err != nil {"},
		"../service/gemini_chat_completions_compat_service.go": {"if gatewaySSEStarted(c) && !GeminiChatLegacyImageSSE(c) {"},
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, line := range lines {
			require.Equal(t, 1, strings.Count(string(src), line), "%s: %s", file, line)
		}
	}
	src, err := os.ReadFile("gateway_handler_chat_completions.go")
	require.NoError(t, err)
	require.Less(t, strings.Index(string(src), "service.MarkGeminiChatLegacyImageSSE("), strings.Index(string(src), "h.concurrencyHelper.AcquireUserSlotWithWait("), "第一个心跳之前就要打上标记")
}
