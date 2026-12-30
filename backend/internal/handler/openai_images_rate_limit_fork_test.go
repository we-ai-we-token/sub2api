//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

// 二开：/v1/images 上 429 的同号重试与兜底冷却保持合并前（service/openai_images_rate_limit_fork.go）。
//
// service 层有三处 hook 认 Images handler 在 ctx 上打的入站标记 service.WithOpenAIImagesEndpoint：429 同号重试、
// 429 兜底冷却、池模式 model_not_found 冷却（openai_images_pool_mode_model_cooldown_fork.go）。service 层用例都是
// 自己打标记，handler 那一行丢了它们不会红，所以这里从真实的 Images 入口走一遍。

type openAIImagesRateLimitForkRepo struct {
	openAIImagesFailoverAccountRepo
	mu     sync.Mutex
	writes []string
}

func (r *openAIImagesRateLimitForkRepo) note(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, fmt.Sprintf(format, args...))
}

func (r *openAIImagesRateLimitForkRepo) SetRateLimited(_ context.Context, id int64, _ time.Time) error {
	r.note("SetRateLimited %d", id)
	return nil
}

func (r *openAIImagesRateLimitForkRepo) SetRateLimitedIfLater(_ context.Context, id int64, _ time.Time) error {
	r.note("SetRateLimitedIfLater %d", id)
	return nil
}

// 429 响应体里的 plan_type 经它落库。
func (r *openAIImagesRateLimitForkRepo) BulkUpdate(_ context.Context, ids []int64, _ service.AccountBulkUpdate) (int64, error) {
	r.note("BulkUpdate %v", ids)
	return int64(len(ids)), nil
}

// openAIImagesRateLimitForkUpstream 第一次回额度耗尽、但没带重置时间的 429，之后都正常出图。
type openAIImagesRateLimitForkUpstream struct {
	service.HTTPUpstream
	mu       sync.Mutex
	accounts []int64
}

func (u *openAIImagesRateLimitForkUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.accounts = append(u.accounts, accountID)
	status, body := http.StatusOK, `{"created":1700000000,"data":[{"b64_json":"aGVsbG8="}]}`
	if len(u.accounts) == 1 {
		status, body = http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus"}}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// 合并前：OAuth 号收到不带重置时间的 usage_limit_reached，等 500ms 在同一个号上重试，2 分钟窗口内不写任何账号
// 状态。上游 v0.2.33 是第一次就写冷却并换到下一个号。期望值在合并前的提交（backup/release-before-v0.2.33）上
// 实跑核对过。
func TestOpenAIImagesRateLimitFork_HandlerKeepsUsageLimitOnSameAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	accounts := make([]service.Account, 0, 2)
	for _, id := range []int64{1, 2} {
		accounts = append(accounts, service.Account{
			ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Priority: int(id),
			Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acct"},
		})
	}
	repo := &openAIImagesRateLimitForkRepo{openAIImagesFailoverAccountRepo: openAIImagesFailoverAccountRepo{accounts: accounts}}
	upstream := &openAIImagesRateLimitForkUpstream{}
	rateLimits := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, rateLimits, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
	rateLimits.SetAccountRuntimeBlocker(gateway)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := NewOpenAIGatewayHandler(gateway, nil, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, nil, cfg)
	h.maxAccountSwitches = 10

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(`{"model":"gpt-image-2","prompt":"a cat"}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	groupID := int64(2333)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID: 99, GroupID: &groupID, User: &service.User{ID: 100},
		Group: &service.Group{ID: groupID, AllowImageGeneration: true, ImageUseResponsesAPI: true},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})

	h.Images(c)

	require.Equal(t, []int64{1, 1}, upstream.accounts, "应当在同一个号上重试；换到 2 号多半是 Images 里的 WithOpenAIImagesEndpoint 丢了")
	require.Empty(t, repo.writes, "同号重试窗口内不写冷却")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "aGVsbG8=")
}
