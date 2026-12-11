//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type countingMediaPriceGroupRepoStub struct {
	GroupRepository
	group *Group
	err   error
	calls int
}

func (s *countingMediaPriceGroupRepoStub) GetByIDLite(_ context.Context, _ int64) (*Group, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.group, nil
}

func newChannelPricingResolverForMixedTest(
	groupID int64,
	model string,
	pricing *ChannelModelPricing,
) (*ModelPricingResolver, *ChannelService) {
	cache := newEmptyChannelCache()
	if pricing != nil {
		cache.pricingByGroupModel[channelModelKey{groupID: groupID, model: model}] = pricing
		cache.channelByGroupID[groupID] = &Channel{ID: groupID, Status: StatusActive}
	}
	cache.loadedAt = time.Now()
	channelService := &ChannelService{}
	channelService.cache.Store(cache)
	return NewModelPricingResolver(channelService, NewBillingService(&config.Config{}, nil)), channelService
}

func TestGeminiNB3_MixedImageTierCountsAndHighestTier(t *testing.T) {
	t.Run("deterministic 1K/2K/4K/8K order and ignores non-whitelist keys", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(5, "", map[string]int{
			ImageBillingSize8K:        1,
			ImageBillingSize1K:        2,
			ImageBillingSize4K:        1,
			ImageBillingSize2K:        1,
			"image_cache_read_tokens": 999,
			"unknown_key":             50,
		})
		require.True(t, ok)
		require.Equal(t, []geminiTierCount{
			{Tier: ImageBillingSize1K, Count: 2},
			{Tier: ImageBillingSize2K, Count: 1},
			{Tier: ImageBillingSize4K, Count: 1},
			{Tier: ImageBillingSize8K, Count: 1},
		}, plan)
	})

	t.Run("ignores non-positive tier counts", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(2, "", map[string]int{
			ImageBillingSize1K: 0,
			ImageBillingSize2K: 1,
			ImageBillingSize4K: 1,
			ImageBillingSize8K: -3,
		})
		require.True(t, ok)
		require.Equal(t, []geminiTierCount{
			{Tier: ImageBillingSize2K, Count: 1},
			{Tier: ImageBillingSize4K, Count: 1},
		}, plan)
	})

	t.Run("allocates undetected remainder to valid inputSize (new tier)", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(3, "4K", map[string]int{
			ImageBillingSize2K: 1,
			ImageBillingSize8K: 1,
		})
		require.True(t, ok)
		require.Equal(t, []geminiTierCount{
			{Tier: ImageBillingSize2K, Count: 1},
			{Tier: ImageBillingSize4K, Count: 1},
			{Tier: ImageBillingSize8K, Count: 1},
		}, plan)
	})

	t.Run("allocates undetected remainder and merges into existing tier", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(4, "2k", map[string]int{
			ImageBillingSize2K: 1,
			ImageBillingSize8K: 1,
		})
		require.True(t, ok)
		require.Equal(t, []geminiTierCount{
			{Tier: ImageBillingSize2K, Count: 3},
			{Tier: ImageBillingSize8K, Count: 1},
		}, plan)
	})

	t.Run("allocates undetected remainder to highest breakdown tier when inputSize invalid", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(3, "auto", map[string]int{
			ImageBillingSize2K: 1,
			ImageBillingSize8K: 1,
		})
		require.True(t, ok)
		require.Equal(t, []geminiTierCount{
			{Tier: ImageBillingSize2K, Count: 1},
			{Tier: ImageBillingSize8K, Count: 2},
		}, plan)
	})

	t.Run("returns false when breakdownSum exceeds resultImageCount", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(2, "4K", map[string]int{
			ImageBillingSize2K: 2,
			ImageBillingSize4K: 1,
		})
		require.False(t, ok)
		require.Nil(t, plan)
	})

	t.Run("returns false when breakdown has no positive whitelisted tiers or count <= 0", func(t *testing.T) {
		plan, ok := geminiMixedImageTierCounts(2, "4K", map[string]int{
			"image_cache_read_tokens": 999,
		})
		require.False(t, ok)
		require.Nil(t, plan)

		plan, ok = geminiMixedImageTierCounts(0, "4K", map[string]int{
			ImageBillingSize2K: 1,
			ImageBillingSize4K: 1,
		})
		require.False(t, ok)
		require.Nil(t, plan)
	})

	t.Run("highestImageTierInBreakdown strictly follows 8K->4K->2K->1K with 2K default", func(t *testing.T) {
		require.Equal(t, ImageBillingSize8K, highestImageTierInBreakdown(map[string]int{
			ImageBillingSize1K:        1,
			ImageBillingSize8K:        1,
			"image_cache_read_tokens": 999,
		}))
		require.Equal(t, ImageBillingSize4K, highestImageTierInBreakdown(map[string]int{
			ImageBillingSize8K: 0,
			ImageBillingSize4K: 1,
			ImageBillingSize1K: 2,
		}))
		require.Equal(t, ImageBillingSize1K, highestImageTierInBreakdown(map[string]int{
			ImageBillingSize1K: 1,
		}))
		require.Equal(t, ImageBillingSize2K, highestImageTierInBreakdown(map[string]int{
			"image_cache_read_tokens": 999,
		}))
		require.Equal(t, ImageBillingSize2K, highestImageTierInBreakdown(nil))
	})
}

func TestGeminiNB3_GatewayCalculateImageCost_8KAndMixedAndTokenMode(t *testing.T) {
	ptrFloat := func(v float64) *float64 { return &v }
	const model = "gemini-nano-banana-3"

	makeImageTiers := func(mode BillingMode) *ChannelModelPricing {
		return &ChannelModelPricing{
			BillingMode: mode,
			Intervals: []PricingInterval{
				{TierLabel: ImageBillingSize1K, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: ImageBillingSize2K, PerRequestPrice: ptrFloat(0.06)},
				{TierLabel: ImageBillingSize4K, PerRequestPrice: ptrFloat(0.12)},
				{TierLabel: ImageBillingSize8K, PerRequestPrice: ptrFloat(0.35)},
			},
		}
	}

	t.Run("single-tier 8K (1 and 2 images) and same-tier 6x2K", func(t *testing.T) {
		groupID := int64(4101)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModeImage))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		apiKey := &APIKey{GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformGemini}}

		cost8K1 := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           1,
				ImageSize:            ImageBillingSize8K,
				ImageSizeByPixelArea: true,
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), cost8K1.BillingMode)
		require.InDelta(t, 0.35, cost8K1.TotalCost, 1e-12)
		require.InDelta(t, 0.35, cost8K1.ActualCost, 1e-12)

		cost8K2 := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            "8k",
				ImageSizeByPixelArea: true,
			},
			apiKey, model, 1.0, 1.5, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), cost8K2.BillingMode)
		require.InDelta(t, 0.70, cost8K2.TotalCost, 1e-12)
		require.InDelta(t, 1.05, cost8K2.ActualCost, 1e-12)

		cost6x2K := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           6,
				ImageSize:            ImageBillingSize2K,
				ImageSizeByPixelArea: true,
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), cost6x2K.BillingMode)
		require.InDelta(t, 0.36, cost6x2K.TotalCost, 1e-12)
		require.InDelta(t, 0.36, cost6x2K.ActualCost, 1e-12)

		// Non-pixel-area path stays on legacy 3-tier classifier ("8K" -> "2K").
		costLegacy := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           1,
				ImageSize:            ImageBillingSize8K,
				ImageSizeByPixelArea: false,
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.InDelta(t, 0.06, costLegacy.TotalCost, 1e-12)
	})

	t.Run("mixed tiers 2K+4K sums per tier", func(t *testing.T) {
		groupID := int64(4102)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModeImage))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		apiKey := &APIKey{GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformGemini}}

		cost := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize4K: 1,
				},
			},
			apiKey, model, 1.0, 2.0, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), cost.BillingMode)
		require.InDelta(t, 0.18, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.36, cost.ActualCost, 1e-12)
	})

	t.Run("channel BillingModePerRequest preserves per_request BillingMode on mixed tiers", func(t *testing.T) {
		groupID := int64(4103)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModePerRequest))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		apiKey := &APIKey{GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformGemini}}

		cost := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize8K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModePerRequest), cost.BillingMode)
		require.InDelta(t, 0.41, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.41, cost.ActualCost, 1e-12)
	})

	t.Run("mixed tiers with undetected remainder allocates to inputSize and fallback to highest tier", func(t *testing.T) {
		groupID := int64(4104)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModeImage))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		apiKey := &APIKey{GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformGemini}}

		// ImageCount=3, ImageInputSize="4K", Breakdown={2K:1, 8K:1} -> 2K + 4K + 8K = 0.06 + 0.12 + 0.35 = 0.53
		cost := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           3,
				ImageSize:            ImageBillingSizeMixed,
				ImageInputSize:       ImageBillingSize4K,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize8K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.InDelta(t, 0.53, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.53, cost.ActualCost, 1e-12)

		// ImageCount=3, ImageInputSize="", Breakdown={2K:1, 8K:1} -> 2K + 2*8K = 0.06 + 0.70 = 0.76
		costFallbackRem := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           3,
				ImageSize:            ImageBillingSizeMixed,
				ImageInputSize:       "",
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize8K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.InDelta(t, 0.76, costFallbackRem.TotalCost, 1e-12)

		// breakdownSum > ImageCount (3 > 2) -> fallback to highest tier (4K) * 2 = 0.24
		costOverflow := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 2,
					ImageBillingSize4K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.InDelta(t, 0.24, costOverflow.TotalCost, 1e-12)
	})

	t.Run("non-tier key image_cache_read_tokens in breakdown is strictly ignored", func(t *testing.T) {
		groupID := int64(4105)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModeImage))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		apiKey := &APIKey{GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformGemini}}

		cost := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K:        1,
					ImageBillingSize4K:        1,
					"image_cache_read_tokens": 999,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.InDelta(t, 0.18, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.18, cost.ActualCost, 1e-12)
	})

	t.Run("group flat 1K/2K/4K plus channel 8K routes 2K to group and 8K to channel", func(t *testing.T) {
		groupID := int64(4106)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModeImage))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		g1, g2, g4 := 0.03, 0.05, 0.10
		apiKey := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:           groupID,
				Platform:     PlatformGemini,
				ImagePrice1K: &g1,
				ImagePrice2K: &g2,
				ImagePrice4K: &g4,
			},
		}

		// Single 8K -> group has no 8K column, falls through to channel 8K ($0.35).
		single8K := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           1,
				ImageSize:            ImageBillingSize8K,
				ImageSizeByPixelArea: true,
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.InDelta(t, 0.35, single8K.TotalCost, 1e-12)

		// Mixed {2K:1, 8K:1} -> 2K uses group flat ($0.05) + 8K uses channel ($0.35) = $0.40.
		mixed := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize8K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), mixed.BillingMode)
		require.InDelta(t, 0.40, mixed.TotalCost, 1e-12)
		require.InDelta(t, 0.40, mixed.ActualCost, 1e-12)
	})

	t.Run("group per-model PricingSourceGroup sums per tier and keeps BillingMode", func(t *testing.T) {
		groupID := int64(4107)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, makeImageTiers(BillingModeImage))
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}
		apiKey := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:       groupID,
				Platform: PlatformGemini,
				ModelPricing: []ChannelModelPricing{
					{
						Models:      []string{model},
						BillingMode: BillingModePerRequest,
						Intervals: []PricingInterval{
							{TierLabel: ImageBillingSize2K, PerRequestPrice: ptrFloat(0.07)},
							{TierLabel: ImageBillingSize8K, PerRequestPrice: ptrFloat(0.42)},
						},
					},
				},
			},
		}

		cost := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize8K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModePerRequest), cost.BillingMode)
		require.InDelta(t, 0.49, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.49, cost.ActualCost, 1e-12)
	})

	t.Run("channel BillingModeToken never double-bills on mixed tiers; ImageCountBilling=true bills per tier", func(t *testing.T) {
		groupID := int64(4108)
		inRate := 1e-5
		outRate := 2e-5
		tokenPricing := &ChannelModelPricing{
			BillingMode: BillingModeToken,
			InputPrice:  &inRate,
			OutputPrice: &outRate,
		}
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, model, tokenPricing)
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
			resolver:       resolver,
		}

		mixedResult := &ForwardResult{
			Model:                model,
			ImageCount:           2,
			ImageEndpoint:        true,
			ImageSize:            ImageBillingSizeMixed,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize2K: 1,
				ImageBillingSize8K: 1,
			},
			Usage: ClaudeUsage{
				InputTokens:  1000,
				OutputTokens: 2000,
			},
		}
		// Expected single token cost: 1000 * 1e-5 + 2000 * 2e-5 = 0.01 + 0.04 = 0.05
		expectedSingleTokenCost := 0.05

		// 1) Via calculateRecordUsageCost with ImageCountBilling=false -> single token cost.
		apiKeyTokenMode := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:                groupID,
				Platform:          PlatformGemini,
				ImageCountBilling: false,
			},
		}
		costRecord := svc.calculateRecordUsageCost(
			context.Background(),
			mixedResult,
			apiKeyTokenMode, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModeToken), costRecord.BillingMode)
		require.InDelta(t, expectedSingleTokenCost, costRecord.TotalCost, 1e-12)

		// 2) Direct calculateImageCost with ImageCountBilling=false & no group flat price -> single token cost (no double-bill).
		costDirect := svc.calculateImageCost(context.Background(), mixedResult, apiKeyTokenMode, model, 1.0)
		require.Equal(t, string(BillingModeToken), costDirect.BillingMode)
		require.InDelta(t, expectedSingleTokenCost, costDirect.TotalCost, 1e-12)

		// 3) Direct calculateImageCost with ImageCountBilling=false & partial flat price (2K set, 8K nil) -> single token cost (no mixed flat+token double-bill).
		g2 := 0.05
		apiKeyPartialFlat := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:                groupID,
				Platform:          PlatformGemini,
				ImageCountBilling: false,
				ImagePrice2K:      &g2,
			},
		}
		costPartialFlat := svc.calculateImageCost(context.Background(), mixedResult, apiKeyPartialFlat, model, 1.0)
		require.Equal(t, string(BillingModeToken), costPartialFlat.BillingMode)
		require.InDelta(t, expectedSingleTokenCost, costPartialFlat.TotalCost, 1e-12)

		// 4) Direct calculateImageCost with ImageCountBilling=false & ALL plan tiers having flat prices (2K + 4K) -> flat per-tier sum.
		g4 := 0.11
		apiKeyAllFlat := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:                groupID,
				Platform:          PlatformGemini,
				ImageCountBilling: false,
				ImagePrice2K:      &g2,
				ImagePrice4K:      &g4,
			},
		}
		mixed2K4K := &ForwardResult{
			Model:                model,
			ImageCount:           2,
			ImageEndpoint:        true,
			ImageSize:            ImageBillingSizeMixed,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize2K: 1,
				ImageBillingSize4K: 1,
			},
			Usage: mixedResult.Usage,
		}
		costAllFlat := svc.calculateImageCost(context.Background(), mixed2K4K, apiKeyAllFlat, model, 1.0)
		require.Equal(t, string(BillingModeImage), costAllFlat.BillingMode)
		require.InDelta(t, 0.16, costAllFlat.TotalCost, 1e-12)

		// 4b) Direct calculateImageCost with ImageCountBilling=false, flat 2K+4K set, but undetected remainder allocates to 8K (no flat price) -> single token cost!
		mixed2K4KWith8KRem := &ForwardResult{
			Model:                model,
			ImageCount:           3,
			ImageEndpoint:        true,
			ImageSize:            ImageBillingSizeMixed,
			ImageInputSize:       ImageBillingSize8K,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize2K: 1,
				ImageBillingSize4K: 1,
			},
			Usage: mixedResult.Usage,
		}
		costRemUnconfigured := svc.calculateImageCost(context.Background(), mixed2K4KWith8KRem, apiKeyAllFlat, model, 1.0)
		require.Equal(t, string(BillingModeToken), costRemUnconfigured.BillingMode)
		require.InDelta(t, expectedSingleTokenCost, costRemUnconfigured.TotalCost, 1e-12)

		// 5) ImageCountBilling=true -> bills per image tier (2K group flat $0.05 + 8K default 6x).
		apiKeyForcePerImage := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:                groupID,
				Platform:          PlatformGemini,
				ImageCountBilling: true,
				ImagePrice2K:      &g2,
			},
		}
		costForce := svc.calculateRecordUsageCost(
			context.Background(),
			mixedResult,
			apiKeyForcePerImage, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), costForce.BillingMode)
		require.InDelta(t, g2+defaultImageGenerationPrice*6, costForce.TotalCost, 1e-12)
	})

	t.Run("no channel or group pricing falls back to default tier prices (1.5x + 6x)", func(t *testing.T) {
		svc := &GatewayService{
			billingService: NewBillingService(&config.Config{}, nil),
		}
		apiKey := &APIKey{GroupID: i64p(4109), Group: &Group{ID: 4109, Platform: PlatformGemini}}

		cost := svc.calculateRecordUsageCost(
			context.Background(),
			&ForwardResult{
				Model:                model,
				ImageCount:           2,
				ImageSize:            ImageBillingSizeMixed,
				ImageSizeByPixelArea: true,
				ImageSizeBreakdown: map[string]int{
					ImageBillingSize2K: 1,
					ImageBillingSize8K: 1,
				},
			},
			apiKey, model, 1.0, 1.0, time.Time{},
		)
		require.Equal(t, string(BillingModeImage), cost.BillingMode)
		require.InDelta(t, defaultImageGenerationPrice*1.5+defaultImageGenerationPrice*6, cost.TotalCost, 1e-12)
	})
}

func TestGeminiNB3_OpenAIGatewayCalculateImageCost_GeminiMixedAndOpenAIUntouched(t *testing.T) {
	ptrFloat := func(v float64) *float64 { return &v }
	const geminiModel = "gemini-nano-banana-3"

	makeImageTiers := func(mode BillingMode) *ChannelModelPricing {
		return &ChannelModelPricing{
			BillingMode: mode,
			Intervals: []PricingInterval{
				{TierLabel: ImageBillingSize1K, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: ImageBillingSize2K, PerRequestPrice: ptrFloat(0.06)},
				{TierLabel: ImageBillingSize4K, PerRequestPrice: ptrFloat(0.12)},
				{TierLabel: ImageBillingSize8K, PerRequestPrice: ptrFloat(0.35)},
			},
		}
	}

	t.Run("Gemini passthrough single 8K bills channel 8K and decision preserves 8K", func(t *testing.T) {
		groupID := int64(4201)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, geminiModel, makeImageTiers(BillingModeImage))
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.resolver = resolver

		apiKey := &APIKey{
			ID:      14201,
			GroupID: i64p(groupID),
			Group: &Group{
				ID:             groupID,
				Platform:       PlatformGemini,
				RateMultiplier: 1.0,
			},
		}
		result := &OpenAIForwardResult{
			RequestID:            "resp_gemini_passthrough_8k",
			Model:                geminiModel,
			ImageCount:           1,
			ImageOutputSizes:     []string{"8192x8192"},
			ImageSizeByPixelArea: true,
			Duration:             time.Second,
		}

		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  result,
			APIKey:  apiKey,
			User:    &User{ID: 24201},
			Account: &Account{ID: 34201, Platform: PlatformGemini},
		}))

		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, usageRepo.lastLog.ImageSize)
		require.Equal(t, ImageBillingSize8K, *usageRepo.lastLog.ImageSize)
		require.NotNil(t, usageRepo.lastLog.BillingTier)
		require.Equal(t, ImageBillingSize8K, *usageRepo.lastLog.BillingTier)
		require.InDelta(t, 0.35, usageRepo.lastLog.TotalCost, 1e-12)
		require.InDelta(t, 0.35, usageRepo.lastLog.ActualCost, 1e-12)

		decision := resolveOpenAIGroupImageBillingDecision(apiKey, result)
		require.Equal(t, ImageBillingSize8K, decision.SizeTier)
		require.Equal(t, ImageBillingSize8K, decision.BillingTier)
	})

	t.Run("Gemini passthrough mixed 2K+4K sums per tier, preserves per_request BillingMode and BillingTier=mixed", func(t *testing.T) {
		groupID := int64(4202)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, geminiModel, makeImageTiers(BillingModePerRequest))
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.resolver = resolver

		apiKey := &APIKey{
			ID:      14202,
			GroupID: i64p(groupID),
			Group: &Group{
				ID:             groupID,
				Platform:       PlatformGemini,
				RateMultiplier: 1.0,
			},
		}
		result := &OpenAIForwardResult{
			RequestID:            "resp_gemini_passthrough_mixed",
			Model:                geminiModel,
			ImageCount:           2,
			ImageOutputSizes:     []string{"2336x1752", "4096x4096"},
			ImageSizeByPixelArea: true,
			Duration:             time.Second,
		}

		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  result,
			APIKey:  apiKey,
			User:    &User{ID: 24202},
			Account: &Account{ID: 34202, Platform: PlatformGemini},
		}))

		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, usageRepo.lastLog.ImageSize)
		require.Equal(t, ImageBillingSizeMixed, *usageRepo.lastLog.ImageSize)
		require.NotNil(t, usageRepo.lastLog.BillingTier)
		require.Equal(t, ImageBillingSizeMixed, *usageRepo.lastLog.BillingTier)
		require.NotNil(t, usageRepo.lastLog.BillingMode)
		require.Equal(t, string(BillingModePerRequest), *usageRepo.lastLog.BillingMode)
		require.InDelta(t, 0.18, usageRepo.lastLog.TotalCost, 1e-12)
		require.InDelta(t, 0.18, usageRepo.lastLog.ActualCost, 1e-12)

		decision := resolveOpenAIGroupImageBillingDecision(apiKey, result)
		require.Equal(t, ImageBillingSizeMixed, decision.SizeTier)
		require.Equal(t, ImageBillingSizeMixed, decision.BillingTier)
	})

	t.Run("Gemini passthrough mixed refreshes group media pricing ONCE before loop and routes 2K to group, 8K to channel", func(t *testing.T) {
		groupID := int64(4203)
		g2 := 0.05
		resolver, channelService := newChannelPricingResolverForMixedTest(groupID, geminiModel, makeImageTiers(BillingModeImage))
		groupRepo := &countingMediaPriceGroupRepoStub{
			group: &Group{
				ID:             groupID,
				Platform:       PlatformGemini,
				RateMultiplier: 1.0,
				ImagePrice2K:   &g2,
			},
		}
		channelService.groupRepo = groupRepo

		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.channelService = channelService
		svc.resolver = resolver

		// Stale auth snapshot omits group flat prices (all nil & zero multipliers -> triggers refresh).
		apiKey := &APIKey{
			ID:      14203,
			GroupID: i64p(groupID),
			Group: &Group{
				ID:             groupID,
				Platform:       PlatformGemini,
				RateMultiplier: 1.0,
			},
		}
		result := &OpenAIForwardResult{
			Model:                geminiModel,
			ImageCount:           3,
			ImageSize:            ImageBillingSizeMixed,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize1K:        1,
				ImageBillingSize2K:        1,
				ImageBillingSize8K:        1,
				"image_cache_read_tokens": 500,
			},
		}

		cost := svc.calculateOpenAIImageCost(context.Background(), geminiModel, apiKey, result, 1.0)
		require.Equal(t, 1, groupRepo.calls, "must hydrate stale group media pricing at most once before loop")
		// 1K -> channel ($0.04) + 2K -> hydrated group flat ($0.05) + 8K -> channel ($0.35) = $0.44
		require.Equal(t, string(BillingModeImage), cost.BillingMode)
		require.InDelta(t, 0.44, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.44, cost.ActualCost, 1e-12)
	})

	t.Run("Gemini passthrough mixed remainder and overflow fallback", func(t *testing.T) {
		groupID := int64(4204)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, geminiModel, makeImageTiers(BillingModeImage))
		svc := newOpenAIRecordUsageServiceForTest(&openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.resolver = resolver
		apiKey := &APIKey{GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformGemini}}

		// Remainder 1 image -> inputSize "4K" -> 2K(0.06) + 4K(0.12) + 8K(0.35) = 0.53
		costRem := svc.calculateOpenAIImageCost(context.Background(), geminiModel, apiKey, &OpenAIForwardResult{
			Model:                geminiModel,
			ImageCount:           3,
			ImageSize:            ImageBillingSizeMixed,
			ImageInputSize:       ImageBillingSize4K,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize2K: 1,
				ImageBillingSize8K: 1,
			},
		}, 1.0)
		require.InDelta(t, 0.53, costRem.TotalCost, 1e-12)

		// Overflow breakdownSum (3) > ImageCount (2) -> fallback to highest tier 8K * 2 = 0.70
		costOverflow := svc.calculateOpenAIImageCost(context.Background(), geminiModel, apiKey, &OpenAIForwardResult{
			Model:                geminiModel,
			ImageCount:           2,
			ImageSize:            ImageBillingSizeMixed,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize2K: 2,
				ImageBillingSize8K: 1,
			},
		}, 1.0)
		require.InDelta(t, 0.70, costOverflow.TotalCost, 1e-12)
	})

	t.Run("Gemini passthrough group per-model PricingSourceGroup sums mixed tiers and preserves per_request", func(t *testing.T) {
		groupID := int64(42041)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, geminiModel, makeImageTiers(BillingModeImage))
		svc := newOpenAIRecordUsageServiceForTest(&openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.resolver = resolver
		apiKey := &APIKey{
			GroupID: i64p(groupID),
			Group: &Group{
				ID:       groupID,
				Platform: PlatformGemini,
				ModelPricing: []ChannelModelPricing{
					{
						Models:      []string{geminiModel},
						BillingMode: BillingModePerRequest,
						Intervals: []PricingInterval{
							{TierLabel: ImageBillingSize2K, PerRequestPrice: ptrFloat(0.07)},
							{TierLabel: ImageBillingSize8K, PerRequestPrice: ptrFloat(0.42)},
						},
					},
				},
			},
		}

		cost := svc.calculateOpenAIImageCost(context.Background(), geminiModel, apiKey, &OpenAIForwardResult{
			Model:                geminiModel,
			ImageCount:           2,
			ImageSize:            ImageBillingSizeMixed,
			ImageSizeByPixelArea: true,
			ImageSizeBreakdown: map[string]int{
				ImageBillingSize2K: 1,
				ImageBillingSize8K: 1,
			},
		}, 1.5)
		require.Equal(t, string(BillingModePerRequest), cost.BillingMode)
		require.InDelta(t, 0.49, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.735, cost.ActualCost, 1e-12)
	})

	t.Run("Gemini passthrough channel BillingModeToken respects ImageCountBilling flag on mixed tiers", func(t *testing.T) {
		groupID := int64(42042)
		inRate := 1e-5
		outRate := 2e-5
		tokenPricing := &ChannelModelPricing{
			BillingMode: BillingModeToken,
			InputPrice:  &inRate,
			OutputPrice: &outRate,
		}
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, geminiModel, tokenPricing)

		// ImageCountBilling=false -> single token cost, BillingTier=nil.
		usageRepoToken := &openAIRecordUsageLogRepoStub{inserted: true}
		svcToken := newOpenAIRecordUsageServiceForTest(usageRepoToken, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svcToken.resolver = resolver
		require.NoError(t, svcToken.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{
				RequestID:            "resp_gemini_token_mode_off",
				Model:                geminiModel,
				ImageCount:           2,
				ImageEndpoint:        true,
				ImageOutputSizes:     []string{"2336x1752", "8192x8192"},
				ImageSizeByPixelArea: true,
				Usage:                OpenAIUsage{InputTokens: 1000, OutputTokens: 2000},
				Duration:             time.Second,
			},
			APIKey: &APIKey{
				ID:      142042,
				GroupID: i64p(groupID),
				Group:   &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1.0, ImageCountBilling: false},
			},
			User:    &User{ID: 242042},
			Account: &Account{ID: 342042, Platform: PlatformGemini},
		}))
		require.NotNil(t, usageRepoToken.lastLog)
		require.Equal(t, string(BillingModeToken), *usageRepoToken.lastLog.BillingMode)
		require.Nil(t, usageRepoToken.lastLog.BillingTier)
		require.InDelta(t, 0.05, usageRepoToken.lastLog.TotalCost, 1e-12)

		// ImageCountBilling=true -> per-tier image billing, BillingTier="mixed".
		g2 := 0.05
		usageRepoCount := &openAIRecordUsageLogRepoStub{inserted: true}
		svcCount := newOpenAIRecordUsageServiceForTest(usageRepoCount, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svcCount.resolver = resolver
		require.NoError(t, svcCount.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{
				RequestID:            "resp_gemini_token_mode_on",
				Model:                geminiModel,
				ImageCount:           2,
				ImageEndpoint:        true,
				ImageOutputSizes:     []string{"2336x1752", "8192x8192"},
				ImageSizeByPixelArea: true,
				Usage:                OpenAIUsage{InputTokens: 1000, OutputTokens: 2000},
				Duration:             time.Second,
			},
			APIKey: &APIKey{
				ID:      142043,
				GroupID: i64p(groupID),
				Group: &Group{
					ID:                groupID,
					Platform:          PlatformGemini,
					RateMultiplier:    1.0,
					ImageCountBilling: true,
					ImagePrice2K:      &g2,
				},
			},
			User:    &User{ID: 242043},
			Account: &Account{ID: 342043, Platform: PlatformGemini},
		}))
		require.NotNil(t, usageRepoCount.lastLog)
		require.Equal(t, string(BillingModeImage), *usageRepoCount.lastLog.BillingMode)
		require.NotNil(t, usageRepoCount.lastLog.BillingTier)
		require.Equal(t, ImageBillingSizeMixed, *usageRepoCount.lastLog.BillingTier)
		require.InDelta(t, g2+defaultImageGenerationPrice*6, usageRepoCount.lastLog.TotalCost, 1e-12)
	})

	t.Run("OpenAI non-pixel-area mixed sizes remain 100% untouched (highest tier x count)", func(t *testing.T) {
		groupID := int64(4205)
		resolver, _ := newChannelPricingResolverForMixedTest(groupID, "gpt-image-2", makeImageTiers(BillingModeImage))
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.resolver = resolver

		apiKey := &APIKey{
			ID:      14205,
			GroupID: i64p(groupID),
			Group: &Group{
				ID:             groupID,
				Platform:       PlatformOpenAI,
				RateMultiplier: 1.0,
			},
		}
		result := &OpenAIForwardResult{
			RequestID:            "resp_openai_mixed_untouched",
			Model:                "gpt-image-2",
			ImageCount:           2,
			ImageOutputSizes:     []string{"2048x2048", "3840x2160"},
			ImageSizeByPixelArea: false,
			Duration:             time.Second,
		}

		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  result,
			APIKey:  apiKey,
			User:    &User{ID: 24205},
			Account: &Account{ID: 34205, Platform: PlatformOpenAI},
		}))

		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, usageRepo.lastLog.ImageSize)
		require.Equal(t, ImageBillingSize4K, *usageRepo.lastLog.ImageSize)
		require.NotNil(t, usageRepo.lastLog.BillingTier)
		require.Equal(t, ImageBillingSize4K, *usageRepo.lastLog.BillingTier)
		// OpenAI still bills highest tier (4K = $0.12) * count (2) = $0.24, NOT 0.06 + 0.12 = 0.18.
		require.InDelta(t, 0.24, usageRepo.lastLog.TotalCost, 1e-12)
		require.InDelta(t, 0.24, usageRepo.lastLog.ActualCost, 1e-12)

		// Even with ImageSize="mixed" or "8K", non-pixel-area decision stays on legacy 3-tier default ("2K").
		legacyDecision := resolveOpenAIGroupImageBillingDecision(apiKey, &OpenAIForwardResult{
			ImageSize:            ImageBillingSizeMixed,
			ImageSizeByPixelArea: false,
		})
		require.Equal(t, ImageBillingSize2K, legacyDecision.SizeTier)
		require.Equal(t, ImageBillingSize2K, legacyDecision.BillingTier)
	})
}
