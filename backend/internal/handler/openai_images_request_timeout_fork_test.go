//go:build unit

package handler

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：生图链路上的「纯 408」保持 v0.2.24 之前的语义（service/openai_images_request_timeout_fork.go）。
// 这里从 Images handler 走完整条 API Key 链路：上游出口对 408 返回 failover，handler 里那一行
// hook 把它还原成用户侧错误。

const openAIImagesRequestTimeoutForkBody = `{"error":{"message":"Model is overloaded, please retry later","type":"rate_limit_error"}}`

type openAIImagesRequestTimeoutForkUpstream struct {
	service.HTTPUpstream
	status int
	body   string

	mu         sync.Mutex
	accountIDs []int64
}

func (u *openAIImagesRequestTimeoutForkUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.mu.Unlock()
	return &http.Response{
		StatusCode: u.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(u.body)),
	}, nil
}

func (u *openAIImagesRequestTimeoutForkUpstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

type openAIImagesRequestTimeoutForkResult struct {
	rec   *httptest.ResponseRecorder
	calls []int64
}

func runOpenAIImagesRequestTimeoutFork(t *testing.T, accountCount int, status int, upstreamBody string, credentials map[string]any) openAIImagesRequestTimeoutForkResult {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(2326)
	accounts := make([]service.Account, 0, accountCount)
	for i := 1; i <= accountCount; i++ {
		creds := map[string]any{"api_key": "sk-test"}
		for k, v := range credentials {
			creds[k] = v
		}
		accounts = append(accounts, service.Account{
			ID:          int64(i),
			Name:        "image-apikey",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Credentials: creds,
		})
	}
	upstream := &openAIImagesRequestTimeoutForkUpstream{status: status, body: upstreamBody}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	gatewayService := service.NewOpenAIGatewayService(
		openAIImagesFailoverAccountRepo{accounts: accounts},
		nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil,
		upstream,
		nil, nil, nil, nil, nil, nil, nil, nil,
	)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	h := NewOpenAIGatewayHandler(
		gatewayService,
		nil,
		service.NewConcurrencyService(nil),
		billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil, nil,
		cfg,
	)
	// 生产默认值：证明「不换号」来自二开 hook，而不是通用预算恰好够小。
	h.maxAccountSwitches = 10

	body := []byte(`{"model":"gpt-image-1","prompt":"a cat","size":"1024x1024"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      99,
		GroupID: &groupID,
		Group:   &service.Group{ID: groupID, AllowImageGeneration: true},
		User:    &service.User{ID: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})

	h.Images(c)
	return openAIImagesRequestTimeoutForkResult{rec: rec, calls: upstream.calls()}
}

// 单账号分组（生产的 adobe 分组就是这个形状）：只打一次上游，客户端拿到 408 + 上游
// type / message，而不是通用出口的 502 "Upstream request failed"。
func TestOpenAIImagesRequestTimeoutFork_SingleAccountKeepsUpstream408(t *testing.T) {
	got := runOpenAIImagesRequestTimeoutFork(t, 1, http.StatusRequestTimeout, openAIImagesRequestTimeoutForkBody, nil)

	require.Len(t, got.calls, 1)
	require.Equal(t, http.StatusRequestTimeout, got.rec.Code, got.rec.Body.String())
	require.Equal(t, "Model is overloaded, please retry later", gjson.GetBytes(got.rec.Body.Bytes(), "error.message").String())
	require.Equal(t, "rate_limit_error", gjson.GetBytes(got.rec.Body.Bytes(), "error.type").String())
}

// 多账号分组：纯 408 不换号。同组账号往往指向同一个中转，换号只会把过载放大。
func TestOpenAIImagesRequestTimeoutFork_MultiAccountDoesNotSwitch(t *testing.T) {
	got := runOpenAIImagesRequestTimeoutFork(t, 4, http.StatusRequestTimeout, openAIImagesRequestTimeoutForkBody, nil)

	require.Len(t, got.calls, 1, "a plain upstream 408 must not be replayed on other accounts")
	require.Equal(t, http.StatusRequestTimeout, got.rec.Code, got.rec.Body.String())
	require.Equal(t, "Model is overloaded, please retry later", gjson.GetBytes(got.rec.Body.Bytes(), "error.message").String())
}

// 没有结构化 body 的 408 同样保留状态码。
func TestOpenAIImagesRequestTimeoutFork_PlainTextBodyKeepsStatus(t *testing.T) {
	got := runOpenAIImagesRequestTimeoutFork(t, 2, http.StatusRequestTimeout, "Request Timeout", nil)

	require.Len(t, got.calls, 1)
	require.Equal(t, http.StatusRequestTimeout, got.rec.Code, got.rec.Body.String())
	require.NotEmpty(t, gjson.GetBytes(got.rec.Body.Bytes(), "error.message").String())
}

// 账号开了自定义错误码但没列 408：合并前就是不带上游细节的 500，不能把上游文案放出来。
func TestOpenAIImagesRequestTimeoutFork_CustomErrorCodesWithout408StayMasked(t *testing.T) {
	got := runOpenAIImagesRequestTimeoutFork(t, 3, http.StatusRequestTimeout, openAIImagesRequestTimeoutForkBody, map[string]any{
		"custom_error_codes_enabled": true,
		"custom_error_codes":         []any{float64(http.StatusTooManyRequests)},
	})

	require.Len(t, got.calls, 1)
	require.Equal(t, http.StatusInternalServerError, got.rec.Code, got.rec.Body.String())
	require.Equal(t, "Upstream gateway error", gjson.GetBytes(got.rec.Body.Bytes(), "error.message").String())
	require.NotContains(t, got.rec.Body.String(), "overloaded")
}

// 对照组一：账号把 408 列进自定义错误码（管理员明确要它停调并换号）时不接管，
// 走的是通用换号与通用耗尽出口——与上面几条的响应形状不同，说明两个出口确实分得开。
func TestOpenAIImagesRequestTimeoutFork_CustomErrorCodesListing408StillFailOver(t *testing.T) {
	got := runOpenAIImagesRequestTimeoutFork(t, 3, http.StatusRequestTimeout, openAIImagesRequestTimeoutForkBody, map[string]any{
		"custom_error_codes_enabled": true,
		"custom_error_codes":         []any{float64(http.StatusRequestTimeout)},
	})

	require.Len(t, got.calls, 3, "an explicit account policy on 408 keeps upstream's failover")
	require.Equal(t, http.StatusBadGateway, got.rec.Code, got.rec.Body.String())
	require.Equal(t, "Upstream request failed", gjson.GetBytes(got.rec.Body.Bytes(), "error.message").String())
}

// 对照组二：其它 failover 状态码不受影响。
func TestOpenAIImagesRequestTimeoutFork_OtherStatusesKeepFailingOver(t *testing.T) {
	got := runOpenAIImagesRequestTimeoutFork(t, 4, http.StatusBadGateway, `{"error":{"message":"upstream down","type":"upstream_error"}}`, nil)

	require.Len(t, got.calls, 4, "5xx failover must still walk every account in the group")
	require.Equal(t, http.StatusBadGateway, got.rec.Code, got.rec.Body.String())
}

// 生产上约千分之二的生图 408 带 error.type=server_error（adobe 中转的 "Upstream temporarily
// unavailable" 等）。合并前客户端收到的是：状态码 408，响应体是上游错误的 JSON，后面紧跟
// handler 追加的一帧 `event: error`（handler 把这种类型判成可重试，但响应已经写出，不换号）。
//
// 下面的期望响应体是在合并前的代码（backup/release-before-v0.2.26）上实际跑出来的，逐字节照抄。
// 生图链路的既有行为不存在「多余」一说：不要「清理」这段尾巴，也不要让它跟着上游的新流程去
// 换号、变成 502。
func TestOpenAIImagesRequestTimeoutFork_ServerErrorTyped408MatchesPreMergeBytes(t *testing.T) {
	const preMergeTail = "event: error\ndata: {\"error\":{\"message\":\"Upstream request failed\",\"type\":\"upstream_error\"}}\n\n"
	for _, upstreamBody := range []string{
		`{"error":{"message":"Upstream temporarily unavailable, please retry","type":"server_error"}}`,
		`{"error":{"message":"temporary image reference failure: fetch image https://static.example.test/a.png: context deadline exceeded","type":"server_error"}}`,
		`{"error":{"message":"Image generation timed out","type":"server_error"}}`,
	} {
		for _, accountCount := range []int{1, 3} {
			got := runOpenAIImagesRequestTimeoutFork(t, accountCount, http.StatusRequestTimeout, upstreamBody, map[string]any{"pool_mode": true})

			require.Len(t, got.calls, 1, upstreamBody)
			require.Equal(t, http.StatusRequestTimeout, got.rec.Code, got.rec.Body.String())
			require.Equal(t, upstreamBody+preMergeTail, got.rec.Body.String())
		}
	}
}
