//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开：/v1/images（OpenAI / Gemini 分组）保持 v0.2.27 之前的 Retry-After 行为
// （service/openai_images_retry_after_fork.go）。期望值是在合并前的提交
// backup/release-before-v0.2.27 上实跑同样的请求得到的，不是推理出来的。

// ---------- 共享函数：带标记（生图）走合并前，不带标记（文本链路 / 上游用例）走上游 ----------

func imagesRetryAfterForkFailoverExhausted(t *testing.T, marked bool, failoverErr *service.UpstreamFailoverError) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	if marked {
		service.MarkOpenAIImagesLegacyRetryAfter(c)
	}
	(&OpenAIGatewayHandler{}).handleFailoverExhausted(c, failoverErr, false)
	return rec
}

func TestOpenAIImagesRetryAfterFork_FailoverExhaustedLegacyOnlyWhenMarked(t *testing.T) {
	const (
		rateLimitBody = `{"error":{"message":"Rate limit reached","type":"rate_limit_error"}}`
		shedBody      = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"server_error","code":"server_is_overloaded"}}`
		serverBody    = `{"error":{"message":"upstream exploded","type":"server_error"}}`
		bodyHint      = `{"error":{"message":"slow down","type":"rate_limit_error","headers":{"retry-after":"45"}}}`
	)
	for _, tc := range []struct {
		name      string
		status    int
		headers   http.Header
		body      string
		legacy    string // 合并前（生图）
		upstream2 string // 上游 v0.2.27（文本链路）
	}{
		{"429_ra600_passthrough_vs_cap", 429, http.Header{"Retry-After": {"600"}}, rateLimitBody, "600", "300"},
		{"429_ra17_same", 429, http.Header{"Retry-After": {"17"}}, rateLimitBody, "17", "17"},
		{"429_far_date_rejected_vs_cap", 429, http.Header{"Retry-After": {"Wed, 21 Oct 2037 07:28:00 GMT"}}, rateLimitBody, "", "300"},
		{"429_shed_passthrough_vs_omit", 429, http.Header{"Retry-After": {"480"}}, shedBody, "480", ""},
		{"503_passthrough_vs_omit", 503, http.Header{"Retry-After": {"30"}}, serverBody, "30", ""},
		{"500_passthrough_vs_omit", 500, http.Header{"Retry-After": {"30"}}, serverBody, "30", ""},
		{"429_body_hint_ignored_vs_used", 429, nil, bodyHint, "", "45"},
		{"429_retry_after_ms_ignored_vs_used", 429, http.Header{"Retry-After-Ms": {"1500"}}, rateLimitBody, "", "2"},
		{"502_garbage_rejected_both", 502, http.Header{"Retry-After": {"soon"}}, serverBody, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mk := func() *service.UpstreamFailoverError {
				return &service.UpstreamFailoverError{StatusCode: tc.status, ResponseBody: []byte(tc.body), ResponseHeaders: tc.headers}
			}
			legacy := imagesRetryAfterForkFailoverExhausted(t, true, mk())
			upstream := imagesRetryAfterForkFailoverExhausted(t, false, mk())

			require.Equal(t, tc.legacy, legacy.Header().Get("Retry-After"), "生图链路：合并前的 copyFailoverRetryAfter")
			require.Equal(t, tc.upstream2, upstream.Header().Get("Retry-After"), "文本链路：上游 applyRateLimitRetryAfter")
			// 标记只影响这一个响应头：状态码与响应体逐字节相同。
			require.Equal(t, upstream.Code, legacy.Code)
			require.Equal(t, upstream.Body.String(), legacy.Body.String())
		})
	}
}

func TestOpenAIImagesRetryAfterFork_NoAccountLegacyOnlyWhenMarked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(7)
	apiKey := &service.APIKey{GroupID: &groupID}
	diag := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true, RetryAfterSeconds: 59}}

	run := func(marked bool) (noAccountErrorClassification, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		if marked {
			service.MarkOpenAIImagesLegacyRetryAfter(c)
		}
		return classifyNoAccountErrorFromGin(c, diag, apiKey, "gpt-image-1", "gpt-image-1", service.PlatformOpenAI), rec
	}
	legacyCls, legacy := run(true)
	upstreamCls, upstream := run(false)

	require.Empty(t, legacy.Header().Get("Retry-After"), "生图链路：合并前无可用账号不带 Retry-After")
	require.Equal(t, "59", upstream.Header().Get("Retry-After"), "文本链路：上游按调度冷却推算")
	require.Equal(t, upstreamCls, legacyCls, "分类结果本身不变，只是生图链路不发这个头")
}

// ---------- 端到端：从 Images / GeminiImages 入口走完整条链路 ----------

type imagesRetryAfterForkRepo struct {
	service.AccountRepository
	mu       sync.Mutex
	accounts []service.Account
}

func (r *imagesRetryAfterForkRepo) of(platforms ...string) []service.Account {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []service.Account{}
	for _, a := range r.accounts {
		for _, p := range platforms {
			if a.Platform == p {
				out = append(out, a)
			}
		}
	}
	return out
}

func (r *imagesRetryAfterForkRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for _, a := range r.of(service.PlatformOpenAI, service.PlatformGemini) {
		if a.ID == id {
			return &a, nil
		}
	}
	return nil, service.ErrNoAvailableAccounts
}
func (r *imagesRetryAfterForkRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, p string) ([]service.Account, error) {
	return r.of(p), nil
}
func (r *imagesRetryAfterForkRepo) ListSchedulableByPlatform(_ context.Context, p string) ([]service.Account, error) {
	return r.of(p), nil
}
func (r *imagesRetryAfterForkRepo) ListSchedulableUngroupedByPlatform(_ context.Context, p string) ([]service.Account, error) {
	return r.of(p), nil
}
func (r *imagesRetryAfterForkRepo) ListSchedulableByGroupIDAndPlatforms(_ context.Context, _ int64, ps []string) ([]service.Account, error) {
	return r.of(ps...), nil
}
func (r *imagesRetryAfterForkRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, ps []string, _ bool) ([]service.Account, error) {
	return r.of(ps...), nil
}
func (r *imagesRetryAfterForkRepo) SetModelRateLimit(context.Context, int64, string, time.Time, ...string) error {
	return nil
}

type imagesRetryAfterForkUpstream struct {
	service.HTTPUpstream
	status int
	header http.Header
	body   string
	mu     sync.Mutex
	calls  []int64
}

func (u *imagesRetryAfterForkUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.calls = append(u.calls, accountID)
	u.mu.Unlock()
	h := http.Header{"Content-Type": {"application/json"}}
	for k, v := range u.header {
		h[k] = v
	}
	return &http.Response{StatusCode: u.status, Header: h, Body: io.NopCloser(strings.NewReader(u.body))}, nil
}

type imagesRetryAfterForkCase struct {
	gemini       bool
	responsesAPI bool
	rateLimitSvc bool
	accounts     []service.Account
	status       int
	header       http.Header
	body         string
	request      string
}

func runImagesRetryAfterFork(t *testing.T, tc imagesRetryAfterForkCase) (*httptest.ResponseRecorder, []int64) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	repo := &imagesRetryAfterForkRepo{accounts: tc.accounts}
	upstream := &imagesRetryAfterForkUpstream{status: tc.status, header: tc.header, body: tc.body}
	var rls *service.RateLimitService
	if tc.rateLimitSvc {
		rls = service.NewRateLimitService(repo, nil, cfg, nil, nil)
	}
	gw := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, rls, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
	var geminiCompat *service.GeminiMessagesCompatService
	if tc.gemini {
		geminiCompat = service.NewGeminiMessagesCompatService(repo, nil, nil, nil, nil, nil, nil, nil, cfg)
	}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := NewOpenAIGatewayHandler(gw, geminiCompat, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, nil, cfg)
	h.maxAccountSwitches = 10

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(tc.request)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	groupID := int64(4243)
	group := &service.Group{ID: groupID, AllowImageGeneration: true, ImageUseResponsesAPI: tc.responsesAPI}
	if tc.gemini {
		group.Platform = service.PlatformGemini
	}
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 99, GroupID: &groupID, Group: group, User: &service.User{ID: 100}})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})
	if tc.gemini {
		h.GeminiImages(c)
	} else {
		h.Images(c)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return rec, append([]int64(nil), upstream.calls...)
}

func imagesRetryAfterForkOAuth(ids ...int64) []service.Account {
	out := []service.Account{}
	for _, id := range ids {
		out = append(out, service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
			Schedulable: true, Priority: int(id), Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acct"}})
	}
	return out
}

func TestOpenAIImagesRetryAfterFork_EndToEndMatchesPreMerge(t *testing.T) {
	const (
		serverBody = `{"error":{"message":"upstream exploded","type":"server_error"}}`
		ctxWinBody = `{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","code":"context_length_exceeded"}}`
		notFound   = `{"error":{"message":"The model gpt-image-2 does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`
		bodyHint   = `{"error":{"message":"slow down","type":"rate_limit_error","headers":{"retry-after":"45"}}}`
	)
	coolUntil := time.Now().Add(90 * time.Second)
	for _, tc := range []struct {
		name        string
		in          imagesRetryAfterForkCase
		status      int
		retryAfter  string
		calls       []int64
		bodyContain string
	}{
		{
			// 搬家后的 Responses 链路换号耗尽：合并前把上游 503 的 Retry-After 原样透传，上游 v0.2.27 不发。
			name:       "responses_link_503_ra30_exhausted",
			in:         imagesRetryAfterForkCase{responsesAPI: true, accounts: imagesRetryAfterForkOAuth(101, 102), status: 503, header: http.Header{"Retry-After": {"30"}}, body: serverBody, request: `{"model":"gpt-image-2","prompt":"a cat"}`},
			status:     http.StatusBadGateway,
			retryAfter: "30",
			calls:      []int64{101, 102},
		},
		{
			// 二开 codex images 端点流式出口走通用 handleErrorResponse：上游 v0.2.27 在那一行给 429 补 Retry-After。
			name:        "codex_stream_429_generic_exit",
			in:          imagesRetryAfterForkCase{accounts: imagesRetryAfterForkOAuth(101), status: 429, header: http.Header{"Retry-After": {"17"}}, body: ctxWinBody, request: `{"model":"gpt-image-2","prompt":"a cat","stream":true}`},
			status:      http.StatusTooManyRequests,
			retryAfter:  "",
			calls:       []int64{101},
			bodyContain: "context window",
		},
		{
			// 通用出口「账号停调、换号」那一支：合并前 UpstreamFailoverError 不带响应头，耗尽时不透传 Retry-After。
			name:       "codex_stream_404_model_not_found_failover_exhausted",
			in:         imagesRetryAfterForkCase{rateLimitSvc: true, accounts: imagesRetryAfterForkOAuth(101, 102), status: 404, header: http.Header{"Retry-After": {"600"}}, body: notFound, request: `{"model":"gpt-image-2","prompt":"a cat","stream":true}`},
			status:     http.StatusBadGateway,
			retryAfter: "",
			calls:      []int64{101, 102},
		},
		{
			// 无可用账号（全部在冷却）：上游 v0.2.27 给 503 补调度推算的 Retry-After，合并前没有。
			name: "no_account_all_rate_limited",
			in: imagesRetryAfterForkCase{accounts: []service.Account{{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive,
				Schedulable: true, RateLimitResetAt: &coolUntil, Credentials: map[string]any{"api_key": "sk"}}}, request: `{"model":"gpt-image-1","prompt":"a cat","size":"1024x1024"}`},
			status:      http.StatusServiceUnavailable,
			retryAfter:  "",
			bodyContain: "No available compatible accounts",
		},
		{
			// Gemini 分组透传：失败转移错误不带响应头，上游 v0.2.27 会从 body 里解析出 45。
			name: "gemini_429_body_hint",
			in: imagesRetryAfterForkCase{gemini: true, accounts: []service.Account{{ID: 201, Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey, Status: service.StatusActive,
				Schedulable: true, Credentials: map[string]any{"api_key": "k", "base_url": "https://gemini-pool.test"}}}, status: 429, body: bodyHint, request: `{"model":"gemini-2.5-flash-image","prompt":"draw"}`},
			status:     http.StatusTooManyRequests,
			retryAfter: "",
			calls:      []int64{201},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, calls := runImagesRetryAfterFork(t, tc.in)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, tc.retryAfter, rec.Header().Get("Retry-After"))
			require.Equal(t, tc.calls, calls)
			if tc.bodyContain != "" {
				require.Contains(t, rec.Body.String(), tc.bodyContain)
			}
		})
	}
}

// ---------- 读源码钉住 hook 行 ----------

func imagesRetryAfterForkFuncBody(t *testing.T, file, signature string) string {
	t.Helper()
	src, err := os.ReadFile(file)
	require.NoError(t, err)
	text := string(src)
	start := strings.Index(text, signature)
	require.GreaterOrEqual(t, start, 0, "%s: %s", file, signature)
	end := strings.Index(text[start+len(signature):], "\nfunc ")
	if end < 0 {
		return text[start:]
	}
	return text[start : start+len(signature)+end]
}

func TestOpenAIImagesRetryAfterFork_HookLines(t *testing.T) {
	images := imagesRetryAfterForkFuncBody(t, "openai_images.go", "func (h *OpenAIGatewayHandler) Images(c *gin.Context) {")
	require.True(t, strings.HasPrefix(strings.SplitN(images, "\n", 3)[1], "\tservice.MarkOpenAIImagesLegacyRetryAfter(c)"),
		"Images 的第一句必须打标记（在任何可能写 Retry-After 的出口之前）")

	gemini := imagesRetryAfterForkFuncBody(t, "gemini_images.go", "func (h *OpenAIGatewayHandler) GeminiImages(c *gin.Context) {")
	require.True(t, strings.HasPrefix(strings.SplitN(gemini, "\n", 3)[1], "\tservice.MarkOpenAIImagesLegacyRetryAfter(c)"),
		"GeminiImages 的第一句必须打标记")

	exhausted := imagesRetryAfterForkFuncBody(t, "openai_gateway_handler.go", "func (h *OpenAIGatewayHandler) handleFailoverExhausted(")
	require.Equal(t, 1, strings.Count(exhausted, "applyOpenAIFailoverRetryAfter(c, failoverErr, h.cfg)"))
	require.NotContains(t, exhausted, "applyRateLimitRetryAfter(", "handleFailoverExhausted 必须经二开分派")

	classify := imagesRetryAfterForkFuncBody(t, "no_account_error.go", "func classifyNoAccountErrorFromGin(")
	require.Equal(t, 1, strings.Count(classify, "applyNoAccountRetryAfter(c, classification)"))
	require.NotContains(t, classify, "classification.applyRetryAfter(c)", "classifyNoAccountErrorFromGin 必须经二开分派")
}

// copyFailoverRetryAfter / isSafeRetryAfter 必须与合并前逐字节相同
// （backup/release-before-v0.2.27:backend/internal/handler/openai_gateway_handler.go:3797-3825）。
const imagesRetryAfterForkPreMergeFuncs = `func copyFailoverRetryAfter(c *gin.Context, headers http.Header) {
	if c == nil || headers == nil {
		return
	}
	retryAfter := strings.TrimSpace(headers.Get("Retry-After"))
	if retryAfter == "" || len(retryAfter) > 128 || strings.ContainsAny(retryAfter, "\r\n") || !isSafeRetryAfter(retryAfter) {
		return
	}
	c.Header("Retry-After", retryAfter)
}

func isSafeRetryAfter(value string) bool {
	digitsOnly := true
	for _, char := range value {
		if char < '0' || char > '9' {
			digitsOnly = false
			break
		}
	}
	if digitsOnly {
		seconds, err := strconv.ParseUint(value, 10, 32)
		return err == nil && seconds <= uint64((7*24*time.Hour)/time.Second)
	}
	retryAt, err := http.ParseTime(value)
	if err != nil {
		return false
	}
	return !retryAt.After(time.Now().Add(7 * 24 * time.Hour))
}
`

func TestOpenAIImagesRetryAfterFork_PreMergeFunctionsVerbatim(t *testing.T) {
	src, err := os.ReadFile("openai_images_retry_after_fork.go")
	require.NoError(t, err)
	text := string(src)
	start := strings.Index(text, "func copyFailoverRetryAfter(")
	require.GreaterOrEqual(t, start, 0)
	require.Equal(t, imagesRetryAfterForkPreMergeFuncs, text[start:])
}
