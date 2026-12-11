//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func nb3HandlerFloatPtr(v float64) *float64 { return &v }

// nb3HandlerMinimalPNGHeader 构造仅含 PNG 签名 + IHDR 的合法图像头，可快速模拟 8192x8192 / 4096x4096 / 2336x1752。
func nb3HandlerMinimalPNGHeader(width, height int) string {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	_ = binary.Write(&buf, binary.BigEndian, uint32(13))
	ihdr := make([]byte, 4+13)
	copy(ihdr[0:4], "IHDR")
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(width))
	binary.BigEndian.PutUint32(ihdr[8:12], uint32(height))
	ihdr[12] = 8
	ihdr[13] = 6
	buf.Write(ihdr)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(ihdr))
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// Review Focus #4：正向与反向别名 + snake_case generation_config.image_config.image_size="8k" + 10MB 参考图（inlineData & inline_data）。
func TestGeminiNB3_NativeInflightEstimate_AliasAndSnakeCase8KAndRefImage(t *testing.T) {
	refBase64 := strings.Repeat("A", 10*1024*1024) // 10 MiB reference image base64

	inlineKeyCases := []struct {
		name      string
		inlineKey string
		cfgJSON   string
		wantSize  string
	}{
		{
			name:      "snake_case_8k_with_inlineData",
			inlineKey: "inlineData",
			cfgJSON:   `"generation_config":{"image_config":{"image_size":"8k"}}`,
			wantSize:  "8k",
		},
		{
			name:      "snake_case_8k_with_inline_data",
			inlineKey: "inline_data",
			cfgJSON:   `"generation_config":{"image_config":{"image_size":"8k"}}`,
			wantSize:  "8k",
		},
		{
			name:      "camelCase_8K_with_inlineData",
			inlineKey: "inlineData",
			cfgJSON:   `"generationConfig":{"imageConfig":{"imageSize":"8K"}}`,
			wantSize:  "8K",
		},
	}

	aliasCases := []struct {
		name         string
		requestModel string
		mappedModel  string
		wantMatched  bool
	}{
		{
			name:         "forward_alias_to_nb3",
			requestModel: "nb3-custom",
			mappedModel:  "gemini-nano-banana-3",
			wantMatched:  true,
		},
		{
			name:         "reverse_alias_from_nb3",
			requestModel: "gemini-nano-banana-3",
			mappedModel:  "custom-alias",
			wantMatched:  true,
		},
		{
			name:         "forward_alias_to_nb21",
			requestModel: "nb21-custom",
			mappedModel:  "gemini-nano-banana-2.1",
			wantMatched:  true,
		},
		{
			name:         "reverse_alias_from_nb21",
			requestModel: "gemini-nano-banana-2.1",
			mappedModel:  "custom-upstream-21",
			wantMatched:  true,
		},
		{
			name:         "non_image_text_model_untouched",
			requestModel: "gemini-2.5-pro",
			mappedModel:  "gemini-2.5-pro",
			wantMatched:  false,
		},
	}

	for _, ac := range aliasCases {
		for _, ic := range inlineKeyCases {
			t.Run(ac.name+"/"+ic.name, func(t *testing.T) {
				body := []byte(fmt.Sprintf(
					`{"contents":[{"role":"user","parts":[{"text":"edit this"},{%q:{"mimeType":"image/png","data":%q}}]}],%s}`,
					ic.inlineKey, refBase64, ic.cfgJSON,
				))
				got := geminiNativeInflightEstimate(ac.requestModel, ac.mappedModel, body)
				require.Equal(t, ac.requestModel, got.Model)
				require.Equal(t, service.InflightEstimateToken, got.Kind)

				if ac.wantMatched {
					require.Equal(t, ic.wantSize, got.ImageSize)
					require.True(t, got.ImageAllow8K)
					// 10MB base64（含两侧双引号共 10MiB+2 字节）必须已被扣减
					expectedBodyBytes := len(body) - (len(refBase64) + 2)
					require.Equal(t, expectedBodyBytes, got.BodyBytes)
					require.Less(t, got.BodyBytes, 1024, "扣除 10MB 参考图后 BodyBytes 应仅剩外层 JSON 文本")
				} else {
					require.Equal(t, len(body), got.BodyBytes, "非生图模型不扣减 inlineData 字节")
					require.Empty(t, got.ImageSize)
					require.False(t, got.ImageAllow8K)
				}
			})
		}
	}
}

type nb3HandlerCaptureImageGenRecordRepo struct {
	mu      sync.Mutex
	records []*service.ImageGenerationRecordInput
}

func (r *nb3HandlerCaptureImageGenRecordRepo) Insert(_ context.Context, input *service.ImageGenerationRecordInput) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := *input
	r.records = append(r.records, &copied)
	return nil
}

func (r *nb3HandlerCaptureImageGenRecordRepo) List(_ context.Context, _ service.ImageGenerationRecordListFilter) ([]*service.ImageGenerationRecord, int64, error) {
	return nil, 0, nil
}

func (r *nb3HandlerCaptureImageGenRecordRepo) snapshot() []*service.ImageGenerationRecordInput {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*service.ImageGenerationRecordInput(nil), r.records...)
}

type nb3HandlerStaticUpstream struct {
	mu           sync.Mutex
	responseBody string
}

func (u *nb3HandlerStaticUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	body := u.responseBody
	u.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func (u *nb3HandlerStaticUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestGeminiNB3_V1BetaHandler_RecordsNanoBanana21And3WithResolvedImageSize(t *testing.T) {
	gin.SetMode(gin.TestMode)

	png8K := nb3HandlerMinimalPNGHeader(8192, 8192)
	png2K := nb3HandlerMinimalPNGHeader(2336, 1752)
	png4K := nb3HandlerMinimalPNGHeader(4096, 4096)

	respSingle8K := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":11340,"totalTokenCount":11350}}`, png8K)
	respMixed2K4K := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q}},{"inlineData":{"mimeType":"image/png","data":%q}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5000,"totalTokenCount":5010}}`, png2K, png4K)
	respSingle2K := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1200,"totalTokenCount":1210}}`, png2K)

	cases := []struct {
		name           string
		requestModel   string
		channelMapping map[string]string
		upstreamBody   string
		wantImageCount int
		wantImageSize  string
	}{
		{
			name:           "nb3_direct_8K",
			requestModel:   "gemini-nano-banana-3",
			upstreamBody:   respSingle8K,
			wantImageCount: 1,
			wantImageSize:  service.ImageBillingSize8K,
		},
		{
			name:           "nb3_forward_alias_mixed_2K_4K",
			requestModel:   "nb3-alias",
			channelMapping: map[string]string{"nb3-alias": "gemini-nano-banana-3"},
			upstreamBody:   respMixed2K4K,
			wantImageCount: 2,
			wantImageSize:  service.ImageBillingSizeMixed,
		},
		{
			name:           "nb3_reverse_alias_mixed_2K_4K",
			requestModel:   "gemini-nano-banana-3",
			channelMapping: map[string]string{"gemini-nano-banana-3": "custom-upstream-nb3"},
			upstreamBody:   respMixed2K4K,
			wantImageCount: 2,
			wantImageSize:  service.ImageBillingSizeMixed,
		},
		{
			name:           "nb21_direct_2K",
			requestModel:   "gemini-nano-banana-2.1",
			upstreamBody:   respSingle2K,
			wantImageCount: 1,
			wantImageSize:  service.ImageBillingSize2K,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			groupID := int64(9300)
			accountID := int64(9301)
			group := &service.Group{
				ID:                   groupID,
				Hydrated:             true,
				Platform:             service.PlatformGemini,
				Status:               service.StatusActive,
				RateMultiplier:       1.0,
				AllowImageGeneration: true,
			}
			account := &service.Account{
				ID:            accountID,
				Platform:      service.PlatformGemini,
				Type:          service.AccountTypeAPIKey,
				Credentials:   map[string]any{"api_key": "test-key", "base_url": "https://gemini-pool.test"},
				Status:        service.StatusActive,
				Schedulable:   true,
				Concurrency:   2,
				Priority:      1,
				AccountGroups: []service.AccountGroup{{AccountID: accountID, GroupID: groupID}},
			}

			ch := service.Channel{
				ID:       93,
				Status:   service.StatusActive,
				GroupIDs: []int64{groupID},
				ModelMapping: map[string]map[string]string{
					service.PlatformGemini: tc.channelMapping,
				},
			}
			channelRepo := &poolAttemptFakeChannelRepo{
				channels:  []service.Channel{ch},
				platforms: map[int64]string{groupID: service.PlatformGemini},
			}
			channelSvc := service.NewChannelService(channelRepo, nil, nil, nil, nil)

			cfg := &config.Config{RunMode: config.RunModeSimple}
			billingSvc := service.NewBillingService(cfg, nil)
			resolver := service.NewModelPricingResolver(channelSvc, billingSvc)
			usageRepo := &forkGeminiRespUsageRepo{}
			billingRepo := &forkGeminiRespBillingRepo{}
			imgRecRepo := &nb3HandlerCaptureImageGenRecordRepo{}
			schedulerSnapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
			billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCacheSvc.Stop)

			gwSvc := service.NewGatewayService(
				nil,
				&fakeGroupRepo{group: group},
				usageRepo,
				billingRepo,
				nil, nil, nil, nil,
				cfg,
				schedulerSnapshot,
				nil,
				billingSvc,
				nil,
				billingCacheSvc,
				nil, nil, nil, nil, nil, nil, nil, nil, nil,
				channelSvc,
				resolver,
				nil, nil, nil,
			)

			upstream := &nb3HandlerStaticUpstream{responseBody: tc.upstreamBody}
			geminiCompat := service.NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, upstream, nil, cfg)
			concurrencySvc := service.NewConcurrencyService(&fakeConcurrencyCache{})

			h := &GatewayHandler{
				gatewayService:               gwSvc,
				geminiCompatService:          geminiCompat,
				billingCacheService:          billingCacheSvc,
				concurrencyHelper:            NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, 0),
				imageGenerationRecordService: service.NewImageGenerationRecordService(imgRecRepo),
				maxAccountSwitches:           1,
				maxAccountSwitchesGemini:     1,
			}

			apiKey := &service.APIKey{
				ID:      9302,
				UserID:  9303,
				GroupID: &groupID,
				Group:   group,
				Status:  service.StatusActive,
				User:    &service.User{ID: 9303, Concurrency: 10, Balance: 100},
			}

			router := gin.New()
			router.POST("/v1beta/models/*modelAction", func(c *gin.Context) {
				c.Set(string(middleware2.ContextKeyAPIKey), apiKey)
				c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})
				h.GeminiV1BetaModels(c)
			})

			reqPath := fmt.Sprintf("/v1beta/models/%s:generateContent", tc.requestModel)
			reqBody := `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`
			req := httptest.NewRequest(http.MethodPost, reqPath, strings.NewReader(reqBody))
			req = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			records := imgRecRepo.snapshot()
			require.Len(t, records, 1, "生图模型（含 nano-banana-2.1/3 与别名）必须落一行 image_generation_records")
			require.True(t, records[0].Success)
			require.Equal(t, tc.wantImageCount, records[0].ImageCount)
			require.Equal(t, tc.wantImageSize, records[0].ImageSize)

			logs := usageRepo.snapshot()
			require.Len(t, logs, 1, "应落一行 usage_logs")
			require.Equal(t, tc.wantImageCount, logs[0].ImageCount)
			require.NotNil(t, logs[0].ImageSize)
			require.Equal(t, tc.wantImageSize, *logs[0].ImageSize)
			require.Equal(t, *logs[0].ImageSize, records[0].ImageSize, "image_generation_records.image_size 必须与 usage_logs.image_size 一致")
		})
	}
}

type nb3HandlerInflightBillingCache struct {
	service.BillingCache
	balance  float64
	mu       sync.Mutex
	reserved []float64
}

func (c *nb3HandlerInflightBillingCache) GetUserBalance(_ context.Context, _ int64) (float64, error) {
	return c.balance, nil
}

func (c *nb3HandlerInflightBillingCache) ReserveInflightBalance(_ context.Context, _ int64, _ string, amount, _ float64, _ time.Duration) (bool, float64, error) {
	c.mu.Lock()
	c.reserved = append(c.reserved, amount)
	c.mu.Unlock()
	return true, 0, nil
}

func (c *nb3HandlerInflightBillingCache) ReleaseInflightBalance(_ context.Context, _ int64, _ string) error {
	return nil
}

func (c *nb3HandlerInflightBillingCache) amounts() []float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]float64(nil), c.reserved...)
}

type nb3HandlerGeminiImagesAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r nb3HandlerGeminiImagesAccountRepo) ListSchedulableByGroupIDAndPlatforms(_ context.Context, _ int64, _ []string) ([]service.Account, error) {
	return append([]service.Account(nil), r.accounts...), nil
}

func TestGeminiNB3_GeminiImagesHandler_PassesSizeAndAllow8KToInflight(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. 源码锚点确认 gemini_images.go 传入 ImageSize: parsed.Size, ImageAllow8K: true
	src, err := os.ReadFile("gemini_images.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "ImageSize: parsed.Size, ImageAllow8K: true")

	// 2. 端到端通过 GeminiImages handler 验证真实预留金额随 size 变化（1K=0.04, 8K=0.35, 省略=0.12）
	groupID := int64(9400)
	model := "gemini-nano-banana-3"
	ch := service.Channel{
		ID:       94,
		Status:   service.StatusActive,
		GroupIDs: []int64{groupID},
		ModelPricing: []service.ChannelModelPricing{{
			Platform:    service.PlatformGemini,
			Models:      []string{model},
			BillingMode: service.BillingModeImage,
			Intervals: []service.PricingInterval{
				{TierLabel: "1K", PerRequestPrice: nb3HandlerFloatPtr(0.04)},
				{TierLabel: "2K", PerRequestPrice: nb3HandlerFloatPtr(0.06)},
				{TierLabel: "4K", PerRequestPrice: nb3HandlerFloatPtr(0.12)},
				{TierLabel: "8K", PerRequestPrice: nb3HandlerFloatPtr(0.35)},
			},
		}},
	}
	channelRepo := &poolAttemptFakeChannelRepo{
		channels:  []service.Channel{ch},
		platforms: map[int64]string{groupID: service.PlatformGemini},
	}
	channelSvc := service.NewChannelService(channelRepo, nil, nil, nil, nil)

	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{
		Enabled:          true,
		DefaultMaxTokens: 1000,
		MaxInputTokens:   200000,
		MaxOutputTokens:  128000,
	}
	billingSvc := service.NewBillingService(cfg, nil)
	resolver := service.NewModelPricingResolver(channelSvc, billingSvc)

	cases := []struct {
		name     string
		body     string
		wantCost float64
	}{
		{
			name:     "size_1K_reserves_0.04",
			body:     `{"model":"gemini-nano-banana-3","prompt":"draw","size":"1K"}`,
			wantCost: 0.04,
		},
		{
			name:     "size_8K_reserves_0.35",
			body:     `{"model":"gemini-nano-banana-3","prompt":"draw","size":"8K"}`,
			wantCost: 0.35,
		},
		{
			name:     "size_omitted_reserves_4K_ceiling_0.12",
			body:     `{"model":"gemini-nano-banana-3","prompt":"draw"}`,
			wantCost: 0.12,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inflightCache := &nb3HandlerInflightBillingCache{balance: 100.0}
			billingCacheSvc := service.NewBillingCacheService(inflightCache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCacheSvc.Stop)

			upstream := &geminiImagesModerationForkUpstream{}
			gwSvc := service.NewOpenAIGatewayService(
				nil, nil, nil, nil, nil, nil, nil,
				cfg,
				nil, nil,
				billingSvc,
				nil,
				billingCacheSvc,
				upstream,
				nil, nil, nil,
				resolver,
				channelSvc,
				nil, nil, nil,
			)
			geminiCompat := service.NewGeminiMessagesCompatService(nb3HandlerGeminiImagesAccountRepo{accounts: []service.Account{{
				ID:          9401,
				Name:        "gemini-nb3-img",
				Platform:    service.PlatformGemini,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{"api_key": "pool-key", "base_url": "https://gemini-pool.test"},
			}}}, nil, nil, nil, nil, nil, nil, nil, cfg)

			h := NewOpenAIGatewayHandler(
				gwSvc,
				geminiCompat,
				service.NewConcurrencyService(nil),
				billingCacheSvc,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
				nil, nil, nil, nil, nil,
				cfg,
			)

			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = req
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
				ID:      9402,
				GroupID: &groupID,
				Group:   &service.Group{ID: groupID, Name: "Gemini-Images", Platform: service.PlatformGemini, RateMultiplier: 1.0, AllowImageGeneration: true},
				User:    &service.User{ID: 9403, Status: service.StatusActive, Balance: 100.0},
			})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 9403})

			h.GeminiImages(c)

			reserved := inflightCache.amounts()
			require.Len(t, reserved, 1, "应登记一次在途预留 (status=%d body=%s)", rec.Code, rec.Body.String())
			require.InDelta(t, tc.wantCost, reserved[0], 1e-9, "GeminiImages 须传入 ImageSize 与 ImageAllow8K=true 以精准估算")
		})
	}
}

// Task 2 Minor #2 折叠单测：断言 adaptOpenAIForwardResultToForwardResult 忠实透传 ImageSizeByPixelArea。
func TestGeminiNB3_AdaptOpenAIForwardResultCopiesImageSizeByPixelArea(t *testing.T) {
	require.Nil(t, adaptOpenAIForwardResultToForwardResult(nil))

	for _, flag := range []bool{true, false} {
		src := &service.OpenAIForwardResult{
			Model:                "gemini-nano-banana-3",
			ImageCount:           2,
			ImageSize:            service.ImageBillingSize8K,
			ImageSizeByPixelArea: flag,
		}
		got := adaptOpenAIForwardResultToForwardResult(src)
		require.NotNil(t, got)
		require.Equal(t, flag, got.ImageSizeByPixelArea, "ImageSizeByPixelArea=%v 必须无损拷贝", flag)
		require.Equal(t, src.ImageCount, got.ImageCount)
		require.Equal(t, src.ImageSize, got.ImageSize)
	}
}

func nb3HandlerMeasureAllocBytesPerCall(runs int, fn func()) uint64 {
	fn()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	if after.TotalAlloc <= before.TotalAlloc {
		return 0
	}
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

func TestGeminiNB3_GeminiInlineDataBytes_ZeroCopyAllocation(t *testing.T) {
	const rawBytes = 3 * 1024 * 1024 // base64 后约 4 MiB
	// 0xFF 0xD8 0xFF 开头 + 0xFF 填充产生大量 '/'，转义后含大量 '\/'
	rawBuf := append([]byte{0xff, 0xd8, 0xff}, bytes.Repeat([]byte{0xff}, rawBytes-3)...)
	jpeg4MiB := base64.StdEncoding.EncodeToString(rawBuf)
	require.GreaterOrEqual(t, len(jpeg4MiB), 4*1024*1024)
	require.Contains(t, jpeg4MiB[:16], "/")

	marshaled, err := json.Marshal(jpeg4MiB)
	require.NoError(t, err)
	escapedLiteral := strings.ReplaceAll(string(marshaled), "/", `\/`)
	require.Contains(t, escapedLiteral[:32], `\/`)

	const maxAllowedBytes uint64 = 64 * 1024
	for _, tc := range []struct {
		name        string
		body        []byte
		wantRawLen  int
		wantSizeStr string
	}{
		{
			name:        "4MiB unescaped inlineData",
			body:        []byte(fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"edit"},{"inlineData":{"mimeType":"image/jpeg","data":"%s"}}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`, jpeg4MiB)),
			wantRawLen:  len(jpeg4MiB) + 2,
			wantSizeStr: "8K",
		},
		{
			name:        "4MiB escaped-slash inlineData",
			body:        []byte(fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"edit"},{"inlineData":{"mimeType":"image/jpeg","data":%s}}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`, escapedLiteral)),
			wantRawLen:  len(escapedLiteral),
			wantSizeStr: "8K",
		},
		{
			name:        "4MiB escaped-slash inline_data",
			body:        []byte(fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"edit"},{"inline_data":{"mime_type":"image/jpeg","data":%s}}]}],"generation_config":{"image_config":{"image_size":"8k"}}}`, escapedLiteral)),
			wantRawLen:  len(escapedLiteral),
			wantSizeStr: "8k",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotLen int
			allocPerCall := nb3HandlerMeasureAllocBytesPerCall(5, func() {
				gotLen = geminiInlineDataBytes(tc.body)
			})
			t.Logf("%s geminiInlineDataBytes: alloc=%d B/call (limit < %d B)", tc.name, allocPerCall, maxAllowedBytes)
			require.Equal(t, tc.wantRawLen, gotLen)
			require.Lessf(t, allocPerCall, maxAllowedBytes, "%s allocated %d B/call (must be < %d)", tc.name, allocPerCall, maxAllowedBytes)

			est := geminiNativeInflightEstimate("gemini-nano-banana-3", "gemini-nano-banana-3", tc.body)
			require.Equal(t, len(tc.body)-tc.wantRawLen, est.BodyBytes)
			require.Equal(t, tc.wantSizeStr, est.ImageSize)
			require.True(t, est.ImageAllow8K)
		})
	}

	// 边界形态：空体、非对象 inlineData、转义键名
	require.Equal(t, 0, geminiInlineDataBytes(nil))
	require.Equal(t, 0, geminiInlineDataBytes([]byte(`{"contents":[{"parts":[{"inlineData":null},{"inline_data":"str"}]}]}`)))
	require.Equal(t, len(`"a\/b"`), geminiInlineDataBytes([]byte(`{"contents":[{"parts":[{"inlineData":{"data":"a\/b"}}]}]}`)))

	// 源码锚定：确认 gateway_inflight_reservation_fork.go 走零拷贝视图，不再调用 gjson.GetBytes(body, "contents")
	src, err := os.ReadFile("gateway_inflight_reservation_fork.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "unsafe.String(unsafe.SliceData(body), len(body))")
	require.Contains(t, string(src), "runtime.KeepAlive(body)")
	require.NotContains(t, string(src), `gjson.GetBytes(body, "contents")`)
}
