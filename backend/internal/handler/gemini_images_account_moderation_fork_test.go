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

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：Gemini 分组 /v1/images（GeminiImages）接上上游 v0.2.27 的「排除账户」选号后审核。
//
// 配置了排除账户时，checkSecurityAudit 只登记待审上下文、直接放行，真正的审核由每条链路
// 选号之后的 rejectSelectedAccountIfModerated 执行。二开独有的 GeminiImages 漏了这一行，
// 等于整段跳过内容审核。这里走完整个 handler：选号 → 审核 → 转发。

type geminiImagesModerationForkAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r geminiImagesModerationForkAccountRepo) ListSchedulableByGroupIDAndPlatforms(_ context.Context, _ int64, _ []string) ([]service.Account, error) {
	return append([]service.Account(nil), r.accounts...), nil
}

type geminiImagesModerationForkUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
}

func (u *geminiImagesModerationForkUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.mu.Unlock()
	// 用户侧 400：GeminiImages 原样写回、不换号、不计费，便于断言「请求确实到了上游」。
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"upstream saw it","type":"invalid_request_error"}}`)),
	}, nil
}

func (u *geminiImagesModerationForkUpstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func runGeminiImagesAccountModerationFork(t *testing.T, accountID int64, prompt string) (*httptest.ResponseRecorder, []int64) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// 审核配置：分组 7 在范围内、排除账户 101、pre_block 关键词 risky-secret。
	modSvc, coord := newDeferredModerationTestSuite(t, nil)

	cfg := &config.Config{RunMode: config.RunModeSimple}
	upstream := &geminiImagesModerationForkUpstream{}
	gatewayService := service.NewOpenAIGatewayService(
		nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil,
		upstream,
		nil, nil, nil, nil, nil, nil, nil, nil,
	)
	geminiCompat := service.NewGeminiMessagesCompatService(geminiImagesModerationForkAccountRepo{accounts: []service.Account{{
		ID:          accountID,
		Name:        "gemini-images",
		Platform:    service.PlatformGemini,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"api_key": "pool-key", "base_url": "https://gemini-pool.test"},
	}}}, nil, nil, nil, nil, nil, nil, nil, cfg)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	h := NewOpenAIGatewayHandler(
		gatewayService,
		geminiCompat,
		service.NewConcurrencyService(nil),
		billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, modSvc, nil, nil,
		cfg,
	)
	h.securityAuditCoordinator = coord

	groupID := int64(7)
	body := []byte(`{"model":"gemini-2.5-flash-image","prompt":"` + prompt + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      11,
		GroupID: &groupID,
		Group:   &service.Group{ID: groupID, Name: "Gemini-Images", Platform: service.PlatformGemini, AllowImageGeneration: true},
		User:    &service.User{ID: 99},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 99})

	h.GeminiImages(c)
	return rec, upstream.calls()
}

// 选中非排除账户：必须补做审核并拦截，不能打到上游。修复前这里是 400（上游原样回写）+ 1 次上游调用。
func TestGeminiImagesAccountModerationFork_NonExcludedAccountIsModerated(t *testing.T) {
	rec, calls := runGeminiImagesAccountModerationFork(t, 202, "please draw risky-secret")

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Equal(t, "content_policy_violation", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), rec.Body.String())
	require.Empty(t, calls, "被审核拦下的请求不得转发上游")
}

// 选中排除账户：按上游语义豁免审核，请求照常转发。
func TestGeminiImagesAccountModerationFork_ExcludedAccountSkipsModeration(t *testing.T) {
	rec, calls := runGeminiImagesAccountModerationFork(t, 101, "please draw risky-secret")

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "upstream saw it", gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
	require.Equal(t, []int64{101}, calls)
}

// 非排除账户 + 安全内容：审核通过，照常转发。
func TestGeminiImagesAccountModerationFork_NonExcludedAccountCleanPromptForwards(t *testing.T) {
	rec, calls := runGeminiImagesAccountModerationFork(t, 202, "a quiet lake")

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "upstream saw it", gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
	require.Equal(t, []int64{202}, calls)
}

// 读源码钉住 hook 行：必须在选号之后、占账号槽位之前，错误写出器与 GeminiImages 选号前那次审核相同。
func TestGeminiImagesAccountModerationFork_HookLine(t *testing.T) {
	src, err := os.ReadFile("gemini_images.go")
	require.NoError(t, err)
	text := string(src)

	const hook = "if rejectSelectedAccountIfModerated(c, account.ID, nil, h.openAISecurityAuditError) {"
	require.Equal(t, 1, strings.Count(text, hook), "GeminiImages 必须恰好一处选号后审核")
	selectAt := strings.Index(text, "h.geminiCompatService.SelectGeminiAPIKeyAccountForImages(")
	hookAt := strings.Index(text, hook)
	slotAt := strings.Index(text, "h.acquireResponsesAccountSlot(")
	require.Positive(t, selectAt)
	require.Less(t, selectAt, hookAt, "审核要在选号之后")
	require.Less(t, hookAt, slotAt, "审核要在占账号槽位之前（被拦下时没有槽位要释放，所以 releaseFunc 传 nil）")
	require.Contains(t, text, "h.openAISecurityAuditError(c, decision)", "选号前那次审核的错误写出器")
}
