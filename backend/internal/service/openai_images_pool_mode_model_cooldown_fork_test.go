//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func forkPoolModeImagesAccount() *Account {
	account := newOpenAIImagesAPIKeyAccount()
	account.Status = StatusActive
	account.Schedulable = true
	account.Credentials["pool_mode"] = true
	return account
}

// 期望值按合并前（backup/release-before-v0.2.28）手写，并在合并前的提交上实跑核对过：
// /v1/images 入站（WithOpenAIImagesEndpoint）的池模式号 404 model_not_found 写 30 分钟模型冷却。
func TestOpenAIImagesPoolModeModelNotFoundCooldownFork(t *testing.T) {
	bodies := map[string]string{
		"error_code": `{"error":{"code":"model_not_found","message":"The model 'gpt-image-2' does not exist"}}`,
		"message":    `{"error":{"message":"model not found: gpt-image-2"}}`,
	}
	for name, errBody := range bodies {
		for _, marked := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/images_endpoint", false: "/no_marker"}[marked], func(t *testing.T) {
				repo := &oauth429RateLimitRepo{}
				rateLimits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
				calls := 0
				upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(errBody))}, nil
				}}
				svc := newOpenAIImagesTestService(upstream)
				svc.rateLimitService = rateLimits
				rateLimits.SetAccountRuntimeBlocker(svc)

				body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
				c, _ := newOpenAIImagesTestContext(t, body)
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				ctx := context.Background()
				if marked {
					ctx = WithOpenAIImagesEndpoint(ctx)
				}
				_, err = svc.ForwardImages(ctx, c, forkPoolModeImagesAccount(), body, parsed, "")
				require.Error(t, err)
				require.Equal(t, 1, calls)
				if marked {
					require.Equal(t, 1, repo.setModelRateLimitCalls)
					require.Equal(t, "gpt-image-2", repo.lastModelRateLimitKey)
					require.WithinDuration(t, time.Now().Add(upstreamModelNotFoundCooldown), repo.lastModelRateLimitedUntil, 5*time.Second)
				} else {
					require.Zero(t, repo.setModelRateLimitCalls)
				}
			})
		}
	}

	t.Run("ratelimit_direct", func(t *testing.T) {
		repo := &modelNotFoundAccountRepoStub{}
		svc := &RateLimitService{accountRepo: repo}
		account := openAIModelNotFoundTempAccount()
		account.Credentials["pool_mode"] = true
		handled := svc.HandleUpstreamModelNotFound(WithOpenAIImagesEndpoint(context.Background()), account, "gpt-image-2", http.StatusNotFound,
			[]byte(`{"error":{"code":"model_not_found","message":"model not found"}}`))
		require.True(t, handled)
		require.Zero(t, repo.tempCalls, "合并前这里不看临时不可调度规则")
		require.Len(t, repo.modelRateLimitCalls, 1)
		require.Equal(t, upstreamModelNotFoundReason, repo.modelRateLimitCalls[0].reason)
	})
}

func TestOpenAIImagesPoolModeModelNotFoundCooldownForkHookLine(t *testing.T) {
	src, err := os.ReadFile("ratelimit_service.go")
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(src), "if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() && !openAIImagesKeepPoolModeModelNotFoundCooldown(ctx) {"))
}
