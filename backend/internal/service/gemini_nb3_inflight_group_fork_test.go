//go:build unit

package service

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func TestGeminiNB3_InflightEstimate_DefaultAndImageBranches(t *testing.T) {
	ctx := context.Background()

	// 1. 渠道配 1K=0.04, 2K=0.06, 4K=0.12, 8K=0.35（BillingModeImage 与 BillingModePerRequest 均测），分组平铺价全 nil
	for _, mode := range []BillingMode{BillingModeImage, BillingModePerRequest} {
		t.Run("channel_"+string(mode)+"_no_flat_group_prices", func(t *testing.T) {
			groupID := int64(610)
			model := "gemini-nano-banana-3"
			ch := Channel{
				ID:       61,
				Status:   StatusActive,
				GroupIDs: []int64{groupID},
				ModelPricing: []ChannelModelPricing{{
					Platform:    PlatformGemini,
					Models:      []string{model},
					BillingMode: mode,
					Intervals: []PricingInterval{
						{TierLabel: "1K", PerRequestPrice: f64p(0.04)},
						{TierLabel: "2K", PerRequestPrice: f64p(0.06)},
						{TierLabel: "4K", PerRequestPrice: f64p(0.12)},
						{TierLabel: "8K", PerRequestPrice: f64p(0.35)},
					},
				}},
			}
			cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformGemini}))
			svc := newInflightEstimateGateway(t, cs)
			apiKey := &APIKey{
				ID:      1,
				User:    &User{ID: 10},
				GroupID: &groupID,
				Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0, AllowImageGeneration: true},
			}

			cases := []struct {
				name string
				size string
				want float64
			}{
				{name: "1K", size: "1K", want: 0.04},
				{name: "2K", size: "2K", want: 0.06},
				{name: "4K", size: "4K", want: 0.12},
				{name: "8K", size: "8K", want: 0.35},
				{name: "8k_lowercase", size: "8k", want: 0.35},
				{name: "8192x8192", size: "8192x8192", want: 0.35},
				{name: "empty_defaults_to_4k_ceiling", size: "", want: 0.12},
				{name: "unknown_defaults_to_4k_ceiling", size: "auto", want: 0.12},
			}

			// /v1beta default: 分支（Kind: InflightEstimateToken, ImageAllow8K: true）
			for _, tc := range cases {
				t.Run("v1beta_default/"+tc.name, func(t *testing.T) {
					est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
						Model:        model,
						BodyBytes:    400,
						Kind:         InflightEstimateToken,
						Units:        1,
						ImageSize:    tc.size,
						ImageAllow8K: true,
					})
					require.True(t, priced)
					require.InDelta(t, tc.want, est, 1e-9)
				})
			}

			// Gemini /v1/images/* 分支（Kind: InflightEstimateImage, ImageAllow8K: true）
			// 绝不被内置 $0.268 或 $0.804 覆盖
			for _, tc := range cases {
				t.Run("gemini_images/"+tc.name, func(t *testing.T) {
					est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
						Model:        model,
						BodyBytes:    400,
						Kind:         InflightEstimateImage,
						Units:        1,
						ImageSize:    tc.size,
						ImageAllow8K: true,
					})
					require.True(t, priced)
					require.InDelta(t, tc.want, est, 1e-9)
				})
			}

			// 验证多张（Units=3）与倍率（RateMultiplier=2）线性缩放
			apiKey.Group.RateMultiplier = 2.0
			est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
				Model:        model,
				Kind:         InflightEstimateImage,
				Units:        3,
				ImageSize:    "8K",
				ImageAllow8K: true,
			})
			require.True(t, priced)
			require.InDelta(t, 0.35*3*2.0, est, 1e-9)
		})
	}

	// 2. 分组配平铺 ImagePrice2K = 0.20 + 渠道 2K=0.06, 8K=0.35：
	//    ImageSize="2K" 估算 0.20、ImageSize="8K" 仍估算 0.35（即便同时存在更高的 ImagePrice4K）
	t.Run("group_flat_2k_plus_channel_8k", func(t *testing.T) {
		groupID := int64(611)
		model := "gemini-nano-banana-3"
		ch := Channel{
			ID:       62,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformGemini,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals: []PricingInterval{
					{TierLabel: "2K", PerRequestPrice: f64p(0.06)},
					{TierLabel: "8K", PerRequestPrice: f64p(0.35)},
				},
			}},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformGemini}))
		svc := newInflightEstimateGateway(t, cs)
		group := &Group{
			ID:                   groupID,
			Platform:             PlatformGemini,
			RateMultiplier:       1.0,
			AllowImageGeneration: true,
			ImagePrice2K:         f64p(0.20),
		}
		apiKey := &APIKey{ID: 2, User: &User{ID: 11}, GroupID: &groupID, Group: group}

		est2K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "2K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.20, est2K, 1e-9, "2K 命中分组平铺价 0.20")

		est8K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "8K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.35, est8K, 1e-9, "8K 在 Group.GetImagePrice 返回 nil，保留渠道 8K 价 0.35，不被默认 0.804 覆盖")

		// 即使分组还配置了高于渠道 8K 价的 ImagePrice4K=0.50，显式请求 8K 时也不应被 4K 覆盖
		group.ImagePrice4K = f64p(0.50)
		est8KWithFlat4K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "8K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.35, est8KWithFlat4K, 1e-9, "显式 8K 仅查 8K 档，不受分组 ImagePrice4K 干扰")
	})

	// 3. 渠道缺配 8K 时：优先 DefaultPerRequestPrice，未填时按 4K -> 2K -> 1K 回落
	t.Run("channel_missing_8k_fallback", func(t *testing.T) {
		groupID := int64(612)
		model := "gemini-nano-banana-3"
		chNoDefault := Channel{
			ID:       63,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformGemini,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals: []PricingInterval{
					{TierLabel: "1K", PerRequestPrice: f64p(0.04)},
					{TierLabel: "2K", PerRequestPrice: f64p(0.06)},
					{TierLabel: "4K", PerRequestPrice: f64p(0.12)},
				},
			}},
		}
		cs := newTestChannelService(makeStandardRepo(chNoDefault, map[int64]string{groupID: PlatformGemini}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      3,
			User:    &User{ID: 12},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0},
		}

		est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateToken,
			Units:        1,
			ImageSize:    "8K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.12, est, 1e-9, "渠道缺配 8K 且无默认价时，回落到最高已配置 4K 档位")

		chWithDefault := Channel{
			ID:       64,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:        PlatformGemini,
				Models:          []string{model},
				BillingMode:     BillingModeImage,
				PerRequestPrice: f64p(0.25),
				Intervals: []PricingInterval{
					{TierLabel: "1K", PerRequestPrice: f64p(0.04)},
					{TierLabel: "4K", PerRequestPrice: f64p(0.12)},
				},
			}},
		}
		cs2 := newTestChannelService(makeStandardRepo(chWithDefault, map[int64]string{groupID: PlatformGemini}))
		svc2 := newInflightEstimateGateway(t, cs2)
		estDef, priced := svc2.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateToken,
			Units:        1,
			ImageSize:    "8K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.25, estDef, 1e-9, "渠道缺配 8K 且配了 DefaultPerRequestPrice 时使用默认价")
	})

	// 4. 无渠道定价且无分组平铺价：ImageAllow8K=true 时 8K 按 NB3 内置价，2K/空按 4K 价（不被 8K 拉高）
	t.Run("no_channel_default_fallback_8k_vs_2k", func(t *testing.T) {
		groupID := int64(613)
		model := "gemini-nano-banana-3"
		svc := newInflightEstimateGateway(t, nil)
		apiKey := &APIKey{
			ID:      4,
			User:    &User{ID: 13},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0},
		}

		est8K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "8K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.3402, est8K, 1e-9, "无渠道配置时显式 8K 按 NB3 内置官方价兜底")

		estEmpty, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.1130, estEmpty, 1e-9, "无渠道配置且省略尺寸时按 NB3 的 4K 价估，不被 8K 拉高")
	})

	// 5. OpenAI /v1/images/*（ImageAllow8K: false）：渠道 4K=0.05 仍取 max(0.05, defaultImageGenerationPrice*2)，与改前 100% 一致
	t.Run("openai_image_allow_8k_false_unchanged", func(t *testing.T) {
		groupID := int64(614)
		model := "gpt-image-2"
		ch := Channel{
			ID:       65,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformOpenAI,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals: []PricingInterval{
					{TierLabel: "1K", PerRequestPrice: f64p(0.02)},
					{TierLabel: "2K", PerRequestPrice: f64p(0.03)},
					{TierLabel: "4K", PerRequestPrice: f64p(0.05)},
				},
			}},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformOpenAI}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      5,
			User:    &User{ID: 14},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1.0},
		}

		est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "1K",
			ImageAllow8K: false,
		})
		require.True(t, priced)
		require.InDelta(t, defaultImageGenerationPrice*2, est, 1e-9, "OpenAI ImageAllow8K=false 保持 max(channel, default*2) 与改前 100% 一致")

		// 即便 ImageAllow8K=false 时渠道存在 8K 区间且传入 ImageSize="1K"，也维持原 maxPerRequestPrice 语义
		chWith8K := Channel{
			ID:       66,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformOpenAI,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals: []PricingInterval{
					{TierLabel: "4K", PerRequestPrice: f64p(0.05)},
					{TierLabel: "8K", PerRequestPrice: f64p(0.90)},
				},
			}},
		}
		csWith8K := newTestChannelService(makeStandardRepo(chWith8K, map[int64]string{groupID: PlatformOpenAI}))
		svcWith8K := newInflightEstimateGateway(t, csWith8K)
		estLegacy, priced := svcWith8K.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "1K",
			ImageAllow8K: false,
		})
		require.True(t, priced)
		require.InDelta(t, 0.90, estLegacy, 1e-9, "ImageAllow8K=false 不走 Gemini 8K 隔离逻辑")
	})

	// 6. BillingModePerRequest 仅配上下文 token 区间（无 1K/2K/4K/8K 标签）时保持 maxPerRequestPrice
	t.Run("per_request_context_tiers_without_image_labels", func(t *testing.T) {
		groupID := int64(615)
		model := "gemini-nano-banana-3"
		maxTok := 1000
		ch := Channel{
			ID:       67,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformGemini,
				Models:      []string{model},
				BillingMode: BillingModePerRequest,
				Intervals: []PricingInterval{
					{MinTokens: 0, MaxTokens: &maxTok, PerRequestPrice: f64p(0.10)},
					{MinTokens: 1000, PerRequestPrice: f64p(0.30)},
				},
			}},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformGemini}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      6,
			User:    &User{ID: 15},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0},
		}

		est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        model,
			Kind:         InflightEstimateToken,
			Units:        1,
			ImageSize:    "1K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, 0.30, est, 1e-9, "纯上下文按次区间不具备图片尺寸标签，仍走 maxPerRequestPrice")
	})
}

func TestGeminiNB3_ImageCountBilling_AllowedForGeminiPlatform(t *testing.T) {
	ctx := context.Background()

	t.Run("AdminService.CreateGroup", func(t *testing.T) {
		repo := &groupRepoStubForAdmin{createID: 101}
		svc := &adminServiceImpl{groupRepo: repo}

		created, err := svc.CreateGroup(ctx, &CreateGroupInput{
			Name:                 "gemini-count-billing",
			Platform:             PlatformGemini,
			RateMultiplier:       1.0,
			AllowImageGeneration: true,
			ImageCountBilling:    true,
		})
		require.NoError(t, err)
		require.True(t, created.AllowImageGeneration)
		require.True(t, created.ImageCountBilling, "PlatformGemini 创建分组应放行 ImageCountBilling=true")

		// PlatformAnthropic 仍被拦截回落为 false
		createdAnthropic, err := svc.CreateGroup(ctx, &CreateGroupInput{
			Name:                 "anthropic-count-billing",
			Platform:             PlatformAnthropic,
			RateMultiplier:       1.0,
			AllowImageGeneration: true,
			ImageCountBilling:    true,
		})
		require.NoError(t, err)
		require.False(t, createdAnthropic.ImageCountBilling, "PlatformAnthropic 仍不允许开启 ImageCountBilling")
	})

	t.Run("AdminService.UpdateGroup", func(t *testing.T) {
		// PlatformGemini + AllowImageGeneration=true → 放行 true
		repoAllow := &groupRepoStubForAdmin{getByID: &Group{
			ID: 201, Name: "gemini-g", Platform: PlatformGemini, AllowImageGeneration: true,
		}}
		svcAllow := &adminServiceImpl{groupRepo: repoAllow}
		updated, err := svcAllow.UpdateGroup(ctx, 201, &UpdateGroupInput{
			ImageCountBilling: boolPtrForImageBillingTest(true),
		})
		require.NoError(t, err)
		require.True(t, updated.ImageCountBilling)

		// PlatformGemini + AllowImageGeneration=false → 回落 false
		repoDeny := &groupRepoStubForAdmin{getByID: &Group{
			ID: 202, Name: "gemini-g2", Platform: PlatformGemini, AllowImageGeneration: false,
		}}
		svcDeny := &adminServiceImpl{groupRepo: repoDeny}
		updatedDeny, err := svcDeny.UpdateGroup(ctx, 202, &UpdateGroupInput{
			ImageCountBilling: boolPtrForImageBillingTest(true),
		})
		require.NoError(t, err)
		require.False(t, updatedDeny.ImageCountBilling, "AllowImageGeneration=false 时应回落 false")

		// PlatformGemini 关闭 AllowImageGeneration 时顺带清理 ImageCountBilling
		repoClear := &groupRepoStubForAdmin{getByID: &Group{
			ID: 203, Name: "gemini-g3", Platform: PlatformGemini, AllowImageGeneration: true, ImageCountBilling: true,
		}}
		svcClear := &adminServiceImpl{groupRepo: repoClear}
		updatedClear, err := svcClear.UpdateGroup(ctx, 203, &UpdateGroupInput{
			AllowImageGeneration: boolPtrForImageBillingTest(false),
		})
		require.NoError(t, err)
		require.False(t, updatedClear.ImageCountBilling)

		// PlatformAnthropic 仍回落 false
		repoAnth := &groupRepoStubForAdmin{getByID: &Group{
			ID: 204, Name: "anth-g", Platform: PlatformAnthropic, AllowImageGeneration: true,
		}}
		svcAnth := &adminServiceImpl{groupRepo: repoAnth}
		updatedAnth, err := svcAnth.UpdateGroup(ctx, 204, &UpdateGroupInput{
			ImageCountBilling: boolPtrForImageBillingTest(true),
		})
		require.NoError(t, err)
		require.False(t, updatedAnth.ImageCountBilling)
	})

	t.Run("GroupService.Update", func(t *testing.T) {
		// PlatformGemini + AllowImageGeneration=true → 放行
		repoAllow := &groupRepoStubForAdmin{getByID: &Group{
			ID: 301, Platform: PlatformGemini, AllowImageGeneration: true,
		}}
		svcAllow := NewGroupService(repoAllow, nil)
		updated, err := svcAllow.Update(ctx, 301, UpdateGroupRequest{
			ImageCountBilling: boolPtrForImageBillingTest(true),
		})
		require.NoError(t, err)
		require.True(t, updated.ImageCountBilling)

		// PlatformGemini + AllowImageGeneration=false → 拒绝并返回含 gemini 的错误文案
		repoNoImg := &groupRepoStubForAdmin{getByID: &Group{
			ID: 302, Platform: PlatformGemini, AllowImageGeneration: false,
		}}
		svcNoImg := NewGroupService(repoNoImg, nil)
		_, err = svcNoImg.Update(ctx, 302, UpdateGroupRequest{
			ImageCountBilling: boolPtrForImageBillingTest(true),
		})
		require.ErrorContains(t, err, "image_count_billing")
		require.ErrorContains(t, err, "gemini")

		// PlatformGemini 关闭生图后未显式传 ImageCountBilling 时自动回落 false
		repoAutoClear := &groupRepoStubForAdmin{getByID: &Group{
			ID: 303, Platform: PlatformGemini, AllowImageGeneration: false, ImageCountBilling: true,
		}}
		svcAutoClear := NewGroupService(repoAutoClear, nil)
		cleared, err := svcAutoClear.Update(ctx, 303, UpdateGroupRequest{})
		require.NoError(t, err)
		require.False(t, cleared.ImageCountBilling)

		// PlatformAnthropic 仍拒绝
		repoAnth := &groupRepoStubForAdmin{getByID: &Group{
			ID: 304, Platform: PlatformAnthropic, AllowImageGeneration: true,
		}}
		svcAnth := NewGroupService(repoAnth, nil)
		_, err = svcAnth.Update(ctx, 304, UpdateGroupRequest{
			ImageCountBilling: boolPtrForImageBillingTest(true),
		})
		require.ErrorContains(t, err, "image_count_billing")
		require.ErrorContains(t, err, "gemini")
	})
}

// TestGeminiNB3_ForkHookAnchorsPinned 钉住 NB3 8K / 多图层改造跨 Task 2–6 落在上游文件里的核心 hook，
// 防止后续合并上游 release tag 时静默丢失。
func TestGeminiNB3_ForkHookAnchorsPinned(t *testing.T) {
	readSrc := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Clean(rel))
		require.NoError(t, err, "read %s", rel)
		return string(b)
	}

	// Task 2: image_billing_size.go / group.go / model_pricing_resolver.go / billing_service.go / composite_pool_attempt_policy.go
	imgSizeSrc := readSrc("image_billing_size.go")
	require.Regexp(t, regexp.MustCompile(`ImageBillingSize8K\s*=\s*"8K"`), imgSizeSrc)
	require.Contains(t, imgSizeSrc, "func ApplyOpenAIImageBillingResolution")
	require.Contains(t, imgSizeSrc, "func ApplyForwardImageBillingResolution")
	require.Equal(t, 2, strings.Count(imgSizeSrc, "resolveGeminiImageBillingSize(inputSize, outputSizes)"),
		"ApplyOpenAIImageBillingResolution 与 ApplyForwardImageBillingResolution 均须分流 Gemini 面积解析器")

	groupSrc := readSrc("group.go")
	require.Contains(t, groupSrc, "case \"8K\":\n\t\treturn g.ImagePrice8K")
	require.Contains(t, groupSrc, "case ImageBillingSizeMixed:")

	resolverSrc := readSrc("model_pricing_resolver.go")
	require.Contains(t, resolverSrc, "func (r *ModelPricingResolver) LookupRequestTierPrice(")
	require.Contains(t, resolverSrc, "func (r *ModelPricingResolver) LookupRequestTierPriceByContext(")

	billingSrc := readSrc("billing_service.go")
	require.Contains(t, billingSrc, "input.Resolver.LookupRequestTierPrice(resolved, input.SizeTier)")
	require.Contains(t, billingSrc, "input.Resolver.LookupRequestTierPriceByContext(resolved, totalContext)")
	require.Contains(t, billingSrc, "if imageSize == ImageBillingSize8K {")

	compositeSrc := readSrc("../handler/composite_pool_attempt_policy.go")
	require.Regexp(t, regexp.MustCompile(`ImageSizeByPixelArea:\s*src\.ImageSizeByPixelArea`), compositeSrc)

	// Tasks 3–5: gemini_messages_compat_service.go / gemini_images_passthrough.go / gateway_usage_billing.go / openai_gateway_usage.go
	geminiCompatSrc := readSrc("gemini_messages_compat_service.go")
	require.Contains(t, geminiCompatSrc, "ApplyForwardImageBillingResolution(result)")
	require.Regexp(t, regexp.MustCompile(`ImageSizeByPixelArea:\s*true`), geminiCompatSrc)
	require.Contains(t, geminiCompatSrc, "NormalizeGeminiImageBillingTierOrDefault(imageInputSize)")

	geminiPassSrc := readSrc("gemini_images_passthrough.go")
	require.Contains(t, geminiPassSrc, `"gemini-nano-banana-3":`)
	require.Contains(t, geminiPassSrc, "handleGeminiImagesNonStreamingResponse")
	require.Contains(t, geminiPassSrc, "ApplyOpenAIImageBillingResolution(result)")
	require.Regexp(t, regexp.MustCompile(`ImageSizeByPixelArea:\s*true`), geminiPassSrc)

	gwUsageSrc := readSrc("gateway_usage_billing.go")
	require.Contains(t, gwUsageSrc, "sumGeminiMixedImageCosts(")

	openaiUsageSrc := readSrc("openai_gateway_usage.go")
	require.Contains(t, openaiUsageSrc, "sumGeminiMixedImageCosts(")

	// Task 6: billing_inflight_reservation.go / admin_group.go / group_service.go
	inflightSrc := readSrc("billing_inflight_reservation.go")
	require.Regexp(t, regexp.MustCompile(`ImageSize\s+string`), inflightSrc)
	require.Regexp(t, regexp.MustCompile(`ImageAllow8K\s+bool`), inflightSrc)
	require.Equal(t, 2, strings.Count(inflightSrc, "inflightPerRequestPrice(d.resolver, resolved, req)"),
		"estimateOne 的 case InflightEstimateImage 与 default 分支均须调用 inflightPerRequestPrice")
	require.Contains(t, inflightSrc, "inflightImageEstimateTiers(apiKey, req.ImageQuality, req.ImageSize, req.ImageAllow8K)")
	require.Contains(t, inflightSrc, "apiKeyHasConfiguredImagePrice(apiKey, tier)")
	require.Contains(t, inflightSrc, "inflightAllow8K(ctx, apiKey, req)")
	require.Contains(t, inflightSrc, "inflightSliceHasPerRequestImagePrice(ctx, apiKey, models, req)")
	require.Contains(t, inflightSrc, "if cost <= 0 && !onlyConfigured")

	adminGroupSrc := readSrc("admin_group.go")
	require.Contains(t, adminGroupSrc, "platform == PlatformComposite || platform == PlatformOpenAI || platform == PlatformGemini")
	require.Contains(t, adminGroupSrc, "group.Platform != PlatformComposite && group.Platform != PlatformOpenAI && group.Platform != PlatformGemini")

	groupSvcSrc := readSrc("group_service.go")
	require.Equal(t, 2, strings.Count(groupSvcSrc, "group.Platform != PlatformComposite && group.Platform != PlatformOpenAI && group.Platform != PlatformGemini"),
		"GroupService.Update 两处平台校验均须放行 PlatformGemini")

	// Task 6: handler 触点
	gwInflightForkSrc := readSrc("../handler/gateway_inflight_reservation_fork.go")
	require.Contains(t, gwInflightForkSrc, "service.IsGeminiImagesPassthroughModel(requestModel) || service.IsGeminiImagesPassthroughModel(mappedModel)")
	require.Contains(t, gwInflightForkSrc, "service.ExtractGeminiImageInputSize(body)")
	require.Contains(t, gwInflightForkSrc, "req.ImageAllow8K = true")

	v1betaSrc := readSrc("../handler/gemini_v1beta_handler.go")
	require.Contains(t, v1betaSrc, "if service.IsGeminiImagesPassthroughModel(reqModel) || service.IsGeminiImagesPassthroughModel(modelName)")

	geminiImagesSrc := readSrc("../handler/gemini_images.go")
	require.Contains(t, geminiImagesSrc, "ImageSize: parsed.Size, ImageAllow8K: true")

	// Task 6: repository 运营生图报表触点
	reportRepoSrc := readSrc("../repository/operation_image_report_repo.go")
	require.Contains(t, reportRepoSrc, "gemini-nano-banana-2.1")
	require.Contains(t, reportRepoSrc, "gemini-nano-banana-3")
	require.Contains(t, reportRepoSrc, "geminiModelRestrictionWhere()")
}

// TestGeminiNB3_InflightEstimate_ChannelAliasPreservesOnlyConfiguredGuard 覆盖 Finding 1：
// Gemini /v1/images/* 使用渠道模型别名（正向别名、反向别名、含 LiteLLM token 价的反向别名）时，
// primary = [mapped, requested] 中只要任一候选命中按次/按图渠道定价，未定价的兄弟候选同样受
// onlyConfigured 守卫约束，绝不回落至内置默认图价（$0.268/$0.804）或 LiteLLM token 估算；
// 同时确认分组平铺价优先级、无渠道定价回落与 OpenAI (!ImageAllow8K) 行为均保持准确。
func TestGeminiNB3_InflightEstimate_ChannelAliasPreservesOnlyConfiguredGuard(t *testing.T) {
	ctx := context.Background()

	// 对齐 backend/resources/model-pricing/model_prices_and_context_window.json 中的
	// gemini-3-pro-image-preview 条目，配合 DefaultMaxTokens=40000 与 BodyBytes=4000 使裸 token 估算
	// 达到 1000*2e-6 + 40000*1.2e-5 = $0.482 > $0.35（高于渠道最高 8K 档价），
	// 确保 billing_inflight_reservation.go 中 `if cost <= 0 && !onlyConfigured` 守卫非空转。
	const gemini3ProImagePreviewLiteLLMCatalogJSON = `{
		"gemini-3-pro-image-preview": {
			"input_cost_per_image": 0.0011,
			"input_cost_per_token": 2e-06,
			"litellm_provider": "vertex_ai-language-models",
			"max_input_tokens": 65536,
			"max_output_tokens": 32768,
			"max_tokens": 32768,
			"mode": "image_generation",
			"output_cost_per_image": 0.134,
			"output_cost_per_image_token": 0.00012,
			"output_cost_per_token": 1.2e-05
		}
	}`

	newAliasGateway := func(t *testing.T, cs *ChannelService, pricingJSON string, defaultMaxTokens int) *GatewayService {
		t.Helper()
		svc := newInflightEstimateGateway(t, cs)
		if defaultMaxTokens > 0 {
			svc.cfg.Billing.InflightReservation.DefaultMaxTokens = defaultMaxTokens
		}
		if pricingJSON != "" {
			pricingSvc := newStubPricingServiceFromJSON(t, pricingJSON)
			svc.billingService = NewBillingService(svc.cfg, pricingSvc)
			svc.resolver = NewModelPricingResolver(cs, svc.billingService)
		}
		return svc
	}

	assertLiteLLMTokenPrecondition := func(t *testing.T, svc *GatewayService, apiKey *APIKey, requestModel string, bodyBytes int) {
		t.Helper()
		pricing, err := svc.billingService.GetModelPricing(requestModel)
		require.NoError(t, err, "precondition: %s 必须命中已注入的 LiteLLM token 定价", requestModel)
		require.NotNil(t, pricing)
		require.InDelta(t, 2e-6, pricing.InputPricePerToken, 1e-12)
		require.InDelta(t, 1.2e-5, pricing.OutputPricePerToken, 1e-12)

		resolved := svc.resolver.Resolve(ctx, PricingInput{
			Model:   requestModel,
			GroupID: apiKey.GroupID,
			Group:   apiKey.Group,
		})
		require.NotNil(t, resolved)
		require.Equal(t, BillingModeToken, resolved.Mode,
			"precondition: 未命中渠道价的兄弟候选 %s 应解析为 token 模式", requestModel)
		require.Equal(t, PricingSourceLiteLLM, resolved.Source)
		require.NotNil(t, resolved.BasePricing)

		inputTokens, outputTokens := tokenCounts(svc.cfg.Billing.InflightReservation, bodyBytes, 0)
		intervalPricing := svc.resolver.GetIntervalPricing(resolved, inputTokens)
		require.NotNil(t, intervalPricing)
		require.InDelta(t, 2e-6, intervalPricing.InputPricePerToken, 1e-12)
		require.InDelta(t, 1.2e-5, intervalPricing.OutputPricePerToken, 1e-12)

		bareCalc, err := svc.billingService.CalculateCost(requestModel, UsageTokens{
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
		}, 1.0)
		require.NoError(t, err)
		require.Greater(t, bareCalc.ActualCost, 0.35,
			"precondition: %s 裸 token 估算 %.6f 必须严格大于渠道最高 8K 价 0.35（否则删除 && !onlyConfigured 也不会失败）",
			requestModel, bareCalc.ActualCost)

		bareInflight, ok := EstimateInflightReservationCost(
			svc.billingService, svc.cfg.Billing.InflightReservation, requestModel, bodyBytes, 0, 1.0,
		)
		require.True(t, ok)
		require.InDelta(t, bareCalc.ActualCost, bareInflight, 1e-12)
		require.Greater(t, bareInflight, 0.35)
		t.Logf("precondition verified: %s bare token cost=%.6f (inputTokens=%d, outputTokens=%d) > 0.35",
			requestModel, bareCalc.ActualCost, inputTokens, outputTokens)
	}

	aliasVariants := []struct {
		name               string
		requestModel       string
		mappedModel        string
		litellmPricingJSON string
		defaultMaxTokens   int
	}{
		{
			name:         "forward_alias",
			requestModel: "nb3-alias",
			mappedModel:  "gemini-nano-banana-3",
		},
		{
			name:         "reverse_alias",
			requestModel: "gemini-nano-banana-3",
			mappedModel:  "custom-upstream-nb3",
		},
		{
			name:               "reverse_alias_with_litellm_base_token_pricing",
			requestModel:       "gemini-3-pro-image-preview",
			mappedModel:        "custom-upstream-pro-img",
			litellmPricingJSON: gemini3ProImagePreviewLiteLLMCatalogJSON,
			defaultMaxTokens:   40000,
		},
	}

	sizeExpectations := []struct {
		name string
		size string
		want float64
	}{
		{name: "1K", size: "1K", want: 0.04},
		{name: "2K", size: "2K", want: 0.06},
		{name: "4K", size: "4K", want: 0.12},
		{name: "8K", size: "8K", want: 0.35},
		{name: "empty_defaults_to_4k_ceiling", size: "", want: 0.12},
	}

	for _, av := range aliasVariants {
		for _, mode := range []BillingMode{BillingModeImage, BillingModePerRequest} {
			t.Run(av.name+"/"+string(mode)+"/no_group_flat_prices", func(t *testing.T) {
				groupID := int64(630)
				const bodyBytes = 4000
				ch := Channel{
					ID:       630,
					Status:   StatusActive,
					GroupIDs: []int64{groupID},
					ModelMapping: map[string]map[string]string{
						PlatformGemini: {av.requestModel: av.mappedModel},
					},
					ModelPricing: []ChannelModelPricing{{
						Platform:    PlatformGemini,
						Models:      []string{av.mappedModel},
						BillingMode: mode,
						Intervals: []PricingInterval{
							{TierLabel: "1K", PerRequestPrice: f64p(0.04)},
							{TierLabel: "2K", PerRequestPrice: f64p(0.06)},
							{TierLabel: "4K", PerRequestPrice: f64p(0.12)},
							{TierLabel: "8K", PerRequestPrice: f64p(0.35)},
						},
					}},
				}
				cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformGemini}))
				svc := newAliasGateway(t, cs, av.litellmPricingJSON, av.defaultMaxTokens)
				apiKey := &APIKey{
					ID:      630,
					User:    &User{ID: 630},
					GroupID: &groupID,
					Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0, AllowImageGeneration: true},
				}

				if av.litellmPricingJSON != "" {
					assertLiteLLMTokenPrecondition(t, svc, apiKey, av.requestModel, bodyBytes)
				}

				for _, tc := range sizeExpectations {
					t.Run(tc.name, func(t *testing.T) {
						est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
							Model:        av.requestModel,
							BodyBytes:    bodyBytes,
							Kind:         InflightEstimateImage,
							Units:        1,
							ImageSize:    tc.size,
							ImageAllow8K: true,
						})
						require.True(t, priced)
						require.InDelta(t, tc.want, est, 1e-9,
							"别名 %s -> %s (%s, size=%q) 须命中渠道价 %.2f，不得被兄弟候选默认价 $0.268/$0.804 或 token 估算覆盖",
							av.requestModel, av.mappedModel, mode, tc.size, tc.want)
					})
				}
			})
		}

		t.Run(av.name+"/group_flat_2k_plus_channel_2k_8k", func(t *testing.T) {
			groupID := int64(631)
			const bodyBytes = 4000
			ch := Channel{
				ID:       631,
				Status:   StatusActive,
				GroupIDs: []int64{groupID},
				ModelMapping: map[string]map[string]string{
					PlatformGemini: {av.requestModel: av.mappedModel},
				},
				ModelPricing: []ChannelModelPricing{{
					Platform:    PlatformGemini,
					Models:      []string{av.mappedModel},
					BillingMode: BillingModeImage,
					Intervals: []PricingInterval{
						{TierLabel: "2K", PerRequestPrice: f64p(0.06)},
						{TierLabel: "8K", PerRequestPrice: f64p(0.35)},
					},
				}},
			}
			cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformGemini}))
			svc := newAliasGateway(t, cs, av.litellmPricingJSON, av.defaultMaxTokens)
			group := &Group{
				ID:                   groupID,
				Platform:             PlatformGemini,
				RateMultiplier:       1.0,
				AllowImageGeneration: true,
				ImagePrice2K:         f64p(0.20),
			}
			apiKey := &APIKey{ID: 631, User: &User{ID: 631}, GroupID: &groupID, Group: group}

			if av.litellmPricingJSON != "" {
				assertLiteLLMTokenPrecondition(t, svc, apiKey, av.requestModel, bodyBytes)
			}

			est2K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
				Model:        av.requestModel,
				BodyBytes:    bodyBytes,
				Kind:         InflightEstimateImage,
				Units:        1,
				ImageSize:    "2K",
				ImageAllow8K: true,
			})
			require.True(t, priced)
			require.InDelta(t, 0.20, est2K, 1e-9, "别名下 2K 仍尊重分组平铺价 0.20")

			est8K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
				Model:        av.requestModel,
				BodyBytes:    bodyBytes,
				Kind:         InflightEstimateImage,
				Units:        1,
				ImageSize:    "8K",
				ImageAllow8K: true,
			})
			require.True(t, priced)
			require.InDelta(t, 0.35, est8K, 1e-9, "别名下 8K 保持渠道价 0.35，不被内置 0.804 或 token 估算覆盖")

			// 分组额外配置更高的 ImagePrice4K 也不影响显式 8K 估算
			group.ImagePrice4K = f64p(0.50)
			est8KWithFlat4K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
				Model:        av.requestModel,
				BodyBytes:    bodyBytes,
				Kind:         InflightEstimateImage,
				Units:        1,
				ImageSize:    "8K",
				ImageAllow8K: true,
			})
			require.True(t, priced)
			require.InDelta(t, 0.35, est8KWithFlat4K, 1e-9)
		})
	}

	// 渠道仅配置别名映射、所有候选均无按次渠道定价且分组平铺价为 nil 时，仍回落默认图价（8K=4x, 非8K=2x；别名不是 NB3 名字，取两者较高）
	t.Run("alias_without_channel_pricing_still_falls_back_to_default", func(t *testing.T) {
		groupID := int64(632)
		ch := Channel{
			ID:       632,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelMapping: map[string]map[string]string{
				PlatformGemini: {"nb3-alias": "gemini-nano-banana-3"},
			},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformGemini}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      632,
			User:    &User{ID: 632},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0, AllowImageGeneration: true},
		}

		est8K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        "nb3-alias",
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "8K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, defaultImageGenerationPrice*4, est8K, 1e-9)

		est1K, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        "nb3-alias",
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "1K",
			ImageAllow8K: true,
		})
		require.True(t, priced)
		require.InDelta(t, defaultImageGenerationPrice*2, est1K, 1e-9)
	})

	// OpenAI (!ImageAllow8K) 别名仍保持 max(channel, default*2) 原行为不变
	t.Run("openai_alias_image_allow_8k_false_unchanged", func(t *testing.T) {
		groupID := int64(633)
		ch := Channel{
			ID:       633,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelMapping: map[string]map[string]string{
				PlatformOpenAI: {"gpt-img-alias": "gpt-image-2"},
			},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformOpenAI,
				Models:      []string{"gpt-image-2"},
				BillingMode: BillingModeImage,
				Intervals: []PricingInterval{
					{TierLabel: "1K", PerRequestPrice: f64p(0.02)},
					{TierLabel: "4K", PerRequestPrice: f64p(0.05)},
				},
			}},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformOpenAI}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      633,
			User:    &User{ID: 633},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1.0, AllowImageGeneration: true},
		}

		est, priced := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model:        "gpt-img-alias",
			Kind:         InflightEstimateImage,
			Units:        1,
			ImageSize:    "1K",
			ImageAllow8K: false,
		})
		require.True(t, priced)
		require.InDelta(t, defaultImageGenerationPrice*2, est, 1e-9, "OpenAI (!ImageAllow8K) 别名维持 max(channel, default*2) 零变化")
	})
}

// TestGeminiNB3_InflightEstimate_AntigravityIsolation 覆盖 Finding 2：
// /antigravity/v1beta/models/*、composite 路由至 Antigravity、以及 Antigravity 分组
// 共享 geminiNativeInflightEstimate（其会设置 ImageAllow8K=true & ImageSize="1K"），
// 在途预留必须识别有效平台并在 Antigravity 路径上关闭 8K 逻辑，100% 退回改前 maxPerRequestPrice。
func TestGeminiNB3_InflightEstimate_AntigravityIsolation(t *testing.T) {
	model := "gemini-3-pro-image"
	intervals := []PricingInterval{
		{TierLabel: "1K", PerRequestPrice: f64p(0.04)},
		{TierLabel: "4K", PerRequestPrice: f64p(0.12)},
	}
	reqToken1K := InflightEstimateRequest{
		Model:        model,
		BodyBytes:    400,
		Kind:         InflightEstimateToken,
		Units:        1,
		ImageSize:    "1K",
		ImageAllow8K: true,
	}

	// Case A: ctx 带 ctxkey.ForcePlatform = PlatformAntigravity（即便 apiKey.Group.Platform 为 PlatformGemini 或空）
	t.Run("case_A_force_platform_antigravity_overrides_group_platform", func(t *testing.T) {
		for _, groupPlatform := range []string{PlatformGemini, "", PlatformAntigravity, PlatformComposite} {
			t.Run("group_platform_"+groupPlatform, func(t *testing.T) {
				groupID := int64(640)
				ch := Channel{
					ID:       640,
					Status:   StatusActive,
					GroupIDs: []int64{groupID},
					ModelPricing: []ChannelModelPricing{{
						Platform:    PlatformAntigravity,
						Models:      []string{model},
						BillingMode: BillingModeImage,
						Intervals:   intervals,
					}},
				}
				// 渠道侧以 PlatformComposite 挂入 Antigravity 定价（或通过 Group.ModelPricing），
				// 确保在 ForcePlatform=antigravity 下能查到 1K=0.04, 4K=0.12 这条 Antigravity 渠道价。
				cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformComposite}))
				svc := newInflightEstimateGateway(t, cs)
				apiKey := &APIKey{
					ID:      640,
					User:    &User{ID: 640},
					GroupID: &groupID,
					Group:   &Group{ID: groupID, Platform: groupPlatform, RateMultiplier: 1.0},
				}

				forceCtx := context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformAntigravity)
				est, priced := svc.EstimateInflightReservation(forceCtx, apiKey, reqToken1K)
				require.True(t, priced)
				require.InDelta(t, 0.12, est, 1e-9,
					"ForcePlatform=antigravity (Group.Platform=%q) 须退回改前 maxPerRequestPrice=0.12，不得降为 0.04", groupPlatform)

				// 即便 ctx 同时存在 ResolvedTargetPlatform=gemini，ForcePlatform=antigravity 仍优先
				forceAndResolvedCtx := WithResolvedTargetPlatform(forceCtx, PlatformGemini)
				est2, priced := svc.EstimateInflightReservation(forceAndResolvedCtx, apiKey, reqToken1K)
				require.True(t, priced)
				require.InDelta(t, 0.12, est2, 1e-9, "ForcePlatform 优先级高于 ResolvedTargetPlatform")
			})
		}

		// 同时验证 Group.ModelPricing 下 ForcePlatform=antigravity + Group.Platform=gemini 也退回 0.12
		t.Run("group_model_pricing_with_gemini_group_and_force_antigravity", func(t *testing.T) {
			groupID := int64(641)
			svc := newInflightEstimateGateway(t, nil)
			apiKey := &APIKey{
				ID:      641,
				User:    &User{ID: 641},
				GroupID: &groupID,
				Group: &Group{
					ID:             groupID,
					Platform:       PlatformGemini,
					RateMultiplier: 1.0,
					ModelPricing: []ChannelModelPricing{{
						Platform:    PlatformAntigravity,
						Models:      []string{model},
						BillingMode: BillingModeImage,
						Intervals:   intervals,
					}},
				},
			}
			forceCtx := context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformAntigravity)
			est, priced := svc.EstimateInflightReservation(forceCtx, apiKey, reqToken1K)
			require.True(t, priced)
			require.InDelta(t, 0.12, est, 1e-9)
		})

		// 同时验证 Kind=InflightEstimateImage 在 ForcePlatform=antigravity 下也关闭 allow8K（走 max(0.12, default*2)=0.268）
		t.Run("image_kind_with_force_antigravity_disables_allow8k", func(t *testing.T) {
			groupID := int64(642)
			ch := Channel{
				ID:       642,
				Status:   StatusActive,
				GroupIDs: []int64{groupID},
				ModelPricing: []ChannelModelPricing{{
					Platform:    PlatformAntigravity,
					Models:      []string{model},
					BillingMode: BillingModeImage,
					Intervals:   intervals,
				}},
			}
			cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformAntigravity}))
			svc := newInflightEstimateGateway(t, cs)
			apiKey := &APIKey{
				ID:      642,
				User:    &User{ID: 642},
				GroupID: &groupID,
				Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0},
			}
			forceCtx := context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformAntigravity)
			est, priced := svc.EstimateInflightReservation(forceCtx, apiKey, InflightEstimateRequest{
				Model:        model,
				Kind:         InflightEstimateImage,
				Units:        1,
				ImageSize:    "1K",
				ImageAllow8K: true,
			})
			require.True(t, priced)
			require.InDelta(t, defaultImageGenerationPrice*2, est, 1e-9)
		})
	})

	// Case B: ctx 带 ResolvedTargetPlatform = PlatformAntigravity（composite 路由到 Antigravity，含 pool 候选）
	t.Run("case_B_resolved_target_platform_antigravity", func(t *testing.T) {
		groupID := int64(643)
		ch := Channel{
			ID:       643,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:    PlatformAntigravity,
					Models:      []string{model},
					BillingMode: BillingModeImage,
					Intervals:   intervals,
				},
				{
					Platform:    PlatformGemini,
					Models:      []string{model},
					BillingMode: BillingModeImage,
					Intervals:   intervals,
				},
			},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformComposite}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      643,
			User:    &User{ID: 643},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformComposite, RateMultiplier: 1.0},
		}

		ctxAG := WithResolvedTargetPlatform(context.Background(), PlatformAntigravity)
		est, priced := svc.EstimateInflightReservation(ctxAG, apiKey, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.12, est, 1e-9, "composite 路由到 Antigravity 须返回 maxPerRequestPrice=0.12")

		// composite account_pool 含 antigravity 候选时，Antigravity 候选同样按 0.12 计算
		ctxPoolAG := WithCompositeCandidatePlatforms(context.Background(), []string{PlatformAntigravity})
		estPoolAG, priced := svc.EstimateInflightReservation(ctxPoolAG, apiKey, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.12, estPoolAG, 1e-9, "composite pool 仅含 Antigravity 候选时返回 0.12")

		// composite account_pool 同时含 antigravity + gemini 候选时，保守取 max(0.12, 0.04) = 0.12
		ctxPoolBoth := WithCompositeCandidatePlatforms(context.Background(), []string{PlatformAntigravity, PlatformGemini})
		estPoolBoth, priced := svc.EstimateInflightReservation(ctxPoolBoth, apiKey, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.12, estPoolBoth, 1e-9, "composite pool 跨 Antigravity+Gemini 时 Antigravity 候选按 0.12 计")

		// composite account_pool 仅含 gemini 候选时，仍保留 Gemini 精准 1K 估算 0.04
		ctxPoolGemini := WithCompositeCandidatePlatforms(context.Background(), []string{PlatformGemini})
		estPoolGemini, priced := svc.EstimateInflightReservation(ctxPoolGemini, apiKey, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.04, estPoolGemini, 1e-9, "composite pool 仅含 Gemini 候选时保持 0.04")
	})

	// Case C: apiKey.Group.Platform == PlatformAntigravity（普通 ctx）
	t.Run("case_C_group_platform_antigravity_plain_ctx", func(t *testing.T) {
		groupID := int64(644)
		ch := Channel{
			ID:       644,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformAntigravity,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals:   intervals,
			}},
		}
		cs := newTestChannelService(makeStandardRepo(ch, map[int64]string{groupID: PlatformAntigravity}))
		svc := newInflightEstimateGateway(t, cs)
		apiKey := &APIKey{
			ID:      644,
			User:    &User{ID: 644},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformAntigravity, RateMultiplier: 1.0},
		}

		est, priced := svc.EstimateInflightReservation(context.Background(), apiKey, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.12, est, 1e-9, "Group.Platform=antigravity 须退回 maxPerRequestPrice=0.12")
	})

	// Case D: 正向对照 — Gemini 分组与 composite 路由至 Gemini 仍保留 8K 精准估算 0.04
	t.Run("case_D_gemini_positive_control", func(t *testing.T) {
		groupID := int64(645)
		chGemini := Channel{
			ID:       645,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformGemini,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals:   intervals,
			}},
		}
		csGemini := newTestChannelService(makeStandardRepo(chGemini, map[int64]string{groupID: PlatformGemini}))
		svcGemini := newInflightEstimateGateway(t, csGemini)
		apiKeyGemini := &APIKey{
			ID:      645,
			User:    &User{ID: 645},
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0},
		}

		estGemini, priced := svcGemini.EstimateInflightReservation(context.Background(), apiKeyGemini, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.04, estGemini, 1e-9, "Gemini 分组保持 1K 精准估算 0.04")

		compGroupID := int64(646)
		chComp := Channel{
			ID:       646,
			Status:   StatusActive,
			GroupIDs: []int64{compGroupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformGemini,
				Models:      []string{model},
				BillingMode: BillingModeImage,
				Intervals:   intervals,
			}},
		}
		csComp := newTestChannelService(makeStandardRepo(chComp, map[int64]string{compGroupID: PlatformComposite}))
		svcComp := newInflightEstimateGateway(t, csComp)
		apiKeyComp := &APIKey{
			ID:      646,
			User:    &User{ID: 646},
			GroupID: &compGroupID,
			Group:   &Group{ID: compGroupID, Platform: PlatformComposite, RateMultiplier: 1.0},
		}
		ctxGemini := WithResolvedTargetPlatform(context.Background(), PlatformGemini)
		estCompGemini, priced := svcComp.EstimateInflightReservation(ctxGemini, apiKeyComp, reqToken1K)
		require.True(t, priced)
		require.InDelta(t, 0.04, estCompGemini, 1e-9, "composite 路由至 Gemini 保持 1K 精准估算 0.04")
	})
}
