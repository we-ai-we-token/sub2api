//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// 二开：OpenAI 分组 /v1/images 上 429 的同号重试与兜底冷却保持合并前（openai_images_rate_limit_fork.go）。
// 期望值取自合并前的分类函数原文，以及在合并前的提交（backup/release-before-v0.2.33）上实跑的结果。

const openAIImagesUsageLimitForkBody = `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus"}}`

type openAIImagesRateLimitForkRepo struct {
	mockAccountRepoForGemini
	resetAt    *time.Time
	overwrites int
	extends    int
}

func (r *openAIImagesRateLimitForkRepo) SetRateLimited(_ context.Context, _ int64, resetAt time.Time) error {
	r.overwrites++
	r.resetAt = &resetAt
	return nil
}

func (r *openAIImagesRateLimitForkRepo) SetRateLimitedIfLater(_ context.Context, _ int64, resetAt time.Time) error {
	r.extends++
	if r.resetAt == nil || r.resetAt.Before(resetAt) {
		r.resetAt = &resetAt
	}
	return nil
}

func newOpenAIImagesRateLimitForkService(repo AccountRepository, upstream HTTPUpstream) *OpenAIGatewayService {
	svc := newOpenAIImagesTestService(upstream)
	svc.rateLimitService = NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	svc.rateLimitService.SetAccountRuntimeBlocker(svc)
	return svc
}

// v0232ClassifyOpenAIOAuth429 是合并前（v0.2.32）classifyOpenAIOAuth429 的原文，当裁判用。
func v0232ClassifyOpenAIOAuth429(headers http.Header, responseBody []byte) (openAIOAuth429Disposition, *time.Time) {
	if snapshot := ParseCodexRateLimitHeaders(headers); snapshot != nil {
		if normalized := snapshot.Normalize(); normalized != nil {
			if normalized.Used7dPercent != nil && *normalized.Used7dPercent >= 100 {
				if normalized.Reset7dSeconds != nil {
					now := time.Now()
					resetAt := now.Add(time.Duration(*normalized.Reset7dSeconds) * time.Second)
					return openAIOAuth429Quota7d, &resetAt
				}
				return openAIOAuth429Quota7d, nil
			}
			if normalized.Used5hPercent != nil && *normalized.Used5hPercent >= 100 {
				if normalized.Reset5hSeconds != nil {
					now := time.Now()
					resetAt := now.Add(time.Duration(*normalized.Reset5hSeconds) * time.Second)
					return openAIOAuth429Quota5h, &resetAt
				}
				return openAIOAuth429Quota5h, nil
			}
		}
	}
	if resetAt := calculateOpenAI429ResetTime(headers); resetAt != nil {
		return openAIOAuth429QuotaReset, resetAt
	}
	if resetUnix := parseOpenAIRateLimitResetTime(responseBody); resetUnix != nil {
		resetAt := time.Unix(*resetUnix, 0)
		return openAIOAuth429QuotaReset, &resetAt
	}
	return openAIOAuth429Transient, nil
}

func TestOpenAIImagesRateLimitFork_ClassificationMatchesPreMerge(t *testing.T) {
	codexHeaders := func(used7d, used5h string) http.Header {
		h := http.Header{}
		h.Set("x-codex-primary-used-percent", used7d)
		h.Set("x-codex-primary-reset-after-seconds", "604800")
		h.Set("x-codex-primary-window-minutes", "10080")
		h.Set("x-codex-secondary-used-percent", used5h)
		h.Set("x-codex-secondary-reset-after-seconds", "3600")
		h.Set("x-codex-secondary-window-minutes", "300")
		return h
	}
	headers := map[string]http.Header{
		"none":        nil,
		"below_quota": codexHeaders("37", "20"),
		"quota_7d":    codexHeaders("100", "20"),
		"quota_5h":    codexHeaders("37", "100"),
		"retry_after": {"Retry-After": {"30"}},
	}
	bodies := []string{
		openAIImagesUsageLimitForkBody,
		`{"error":{"code":"usage_limit_reached","message":"limit"}}`,
		`{"error":{"code":" Usage_Limit_Reached ","type":"rate_limit_error"}}`,
		`{"error":{"code":"usage_limit_reached","type":"usage_limit_reached"}}`,
		`{"response":{"error":{"code":"usage_limit_reached"}}}`,
		`{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`,
		`{"error":{"type":"usage_limit_reached","resets_at":4102444800}}`,
		`{"error":{"type":"rate_limit_error","message":"The usage limit has been reached"}}`,
		`{"error":{"type":"rate_limit_exceeded"}}`,
		`usage_limit_reached`,
		``,
	}
	images := WithOpenAIImagesEndpoint(context.Background())
	upstreamOnly := 0
	for name, h := range headers {
		for _, raw := range bodies {
			label := fmt.Sprintf("headers=%s body=%s", name, raw)
			body := []byte(raw)
			want, wantReset := v0232ClassifyOpenAIOAuth429(h, body)
			got, gotReset := classifyOpenAIOAuth429(h, openAIImagesLegacyOAuth429Body(images, h, body))
			require.Equal(t, want, got, label)
			require.Equal(t, wantReset == nil, gotReset == nil, label)
			if wantReset != nil {
				require.WithinDuration(t, *wantReset, *gotReset, 2*time.Second, label)
			}
			require.Equal(t, raw, string(body), "不能改动调用方手里的响应体")
			require.Equal(t, raw, string(openAIImagesLegacyOAuth429Body(context.Background(), h, body)), "没有生图标记时原样返回")
			if current, _ := classifyOpenAIOAuth429(h, body); current != want {
				upstreamOnly++
			}
		}
	}
	require.Positive(t, upstreamOnly, "上游的 usage_limit_reached 分类已不存在时，这个 hook 可以删掉")
}

// 额度耗尽但没带重置时间的 429：合并前在 2 分钟的同号重试窗口里不停调、不写冷却，窗口过了才写 5 秒。
func TestOpenAIImagesRateLimitFork_UsageLimitKeepsAccountDuringRetryWindow(t *testing.T) {
	send := func(ctx context.Context, windowElapsed bool) (*OpenAIGatewayService, *Account, *openAIImagesRateLimitForkRepo) {
		repo := &openAIImagesRateLimitForkRepo{}
		svc := newOpenAIImagesRateLimitForkService(repo, nil)
		account := directImagesTestAccount()
		if windowElapsed {
			svc.openaiOAuth429RetryStartedAt.Store(account.ID, time.Now().Add(-openAIOAuth429RetryWindow-time.Second))
		}
		shouldDisable := svc.handleOpenAIAccountUpstreamError(ctx, account, http.StatusTooManyRequests, http.Header{}, []byte(openAIImagesUsageLimitForkBody), "gpt-image-2")
		require.False(t, shouldDisable)
		return svc, account, repo
	}
	images := WithOpenAIImagesEndpoint(context.Background())

	t.Run("images/within_window", func(t *testing.T) {
		svc, account, repo := send(images, false)
		require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
		require.Zero(t, repo.overwrites+repo.extends)
	})
	t.Run("images/window_elapsed", func(t *testing.T) {
		svc, account, repo := send(images, true)
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
		require.Equal(t, 1, repo.overwrites+repo.extends)
		require.WithinDuration(t, time.Now().Add(defaultRateLimit429CooldownSeconds*time.Second), *repo.resetAt, 2*time.Second)
	})
	t.Run("other_routes_follow_upstream", func(t *testing.T) {
		svc, account, repo := send(context.Background(), false)
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
		require.Equal(t, 1, repo.overwrites+repo.extends)
	})
}

// Responses 桥与直调两个出口：合并前返回「同号重试、每 500ms 一次、最多 2 分钟」的换号错误，带上游原始响应体。
func TestOpenAIImagesRateLimitFork_UsageLimitRetriesOnSameAccount(t *testing.T) {
	forward := func(t *testing.T, ctx context.Context, model string) *UpstreamFailoverError {
		body := []byte(`{"model":"` + model + `","prompt":"draw"}`)
		c, rec := newOpenAIImagesTestContext(t, body)
		c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
		svc := newOpenAIImagesRateLimitForkService(&openAIImagesRateLimitForkRepo{}, &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(openAIImagesUsageLimitForkBody)),
		}})
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(ctx, c, directImagesTestAccount(), body, parsed, "")
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr)
		require.Equal(t, http.StatusTooManyRequests, failoverErr.StatusCode)
		require.Equal(t, openAIImagesUsageLimitForkBody, string(failoverErr.ResponseBody), "换号耗尽后按原始响应体匹配透传规则")
		require.Empty(t, rec.Body.String())
		return failoverErr
	}
	for name, model := range map[string]string{"responses_bridge": "gpt-image-1", "direct_gpt_image_2": "gpt-image-2", "direct_gpt_image_2_6": "gpt-image-2.6-flare"} {
		t.Run(name+"/images", func(t *testing.T) {
			failoverErr := forward(t, WithOpenAIImagesEndpoint(context.Background()), model)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.Equal(t, openAIOAuth429RetryDelay, failoverErr.SameAccountRetryDelay)
			require.WithinDuration(t, time.Now().Add(openAIOAuth429RetryWindow), failoverErr.SameAccountRetryDeadline, 2*time.Second)
		})
		t.Run(name+"/without_marker_follows_upstream", func(t *testing.T) {
			require.False(t, forward(t, context.Background(), model).RetryableOnSameAccount)
		})
	}
}

// 兜底冷却：合并前直接覆盖，哪怕账号上已有更长的冷却。
func TestOpenAIImagesRateLimitFork_FallbackCooldownOverwritesLongerOne(t *testing.T) {
	send := func(ctx context.Context) *openAIImagesRateLimitForkRepo {
		week := time.Now().Add(7 * 24 * time.Hour)
		repo := &openAIImagesRateLimitForkRepo{resetAt: &week}
		svc := newOpenAIImagesRateLimitForkService(repo, nil)
		svc.handleOpenAIAccountUpstreamError(ctx, newOpenAIImagesAPIKeyAccount(), http.StatusTooManyRequests, http.Header{}, []byte(`{"error":{"type":"rate_limit_error","message":"slow"}}`), "gpt-image-2")
		return repo
	}

	t.Run("images", func(t *testing.T) {
		repo := send(WithOpenAIImagesEndpoint(context.Background()))
		require.Equal(t, 1, repo.overwrites)
		require.WithinDuration(t, time.Now().Add(defaultRateLimit429CooldownSeconds*time.Second), *repo.resetAt, 2*time.Second)
	})
	t.Run("other_routes_follow_upstream", func(t *testing.T) {
		repo := send(context.Background())
		require.Equal(t, 1, repo.extends)
		require.WithinDuration(t, time.Now().Add(7*24*time.Hour), *repo.resetAt, 2*time.Second)
	})
}

func TestOpenAIImagesRateLimitForkHookLines(t *testing.T) {
	for file, lines := range map[string][]string{
		"openai_account_runtime_block_fastpath.go": {
			"disposition, resetAt := classifyOpenAIOAuth429(headers, openAIImagesLegacyOAuth429Body(ctx, headers, responseBody))",
		},
		"ratelimit_service.go": {
			"ok && checker.ShouldRetryOpenAIOAuth429(account, headers, openAIImagesLegacyOAuth429Body(ctx, headers, responseBody)) {",
			"s.accountRepo.(ollamaCloudUsageRateLimitExtender); ok && !OpenAIImagesEndpointFromContext(ctx) {",
		},
		"openai_images_responses_upstream.go": {
			"return nil, s.newOpenAIImagesAccountFailoverError(",
		},
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, line := range lines {
			require.Equal(t, 1, strings.Count(string(src), line), "%s: %s", file, line)
		}
	}
}
