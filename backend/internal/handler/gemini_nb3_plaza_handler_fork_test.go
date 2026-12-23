//go:build unit

package handler

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func nb3PlazaHandlerFloatPtr(v float64) *float64 { return &v }

func TestGeminiNB3_ModelPlazaLegacy_8KStrictExplicitAndZeroPrice(t *testing.T) {
	t.Run("explicit 8K returns price_8k with case-insensitive match and cloned pointer", func(t *testing.T) {
		orig8K := 0.35
		p := &service.ChannelModelPricing{
			Platform:    service.PlatformGemini,
			BillingMode: service.BillingModeImage,
			Intervals: []service.PricingInterval{
				{TierLabel: "1K", PerRequestPrice: nb3PlazaHandlerFloatPtr(0.04)},
				{TierLabel: "2K", PerRequestPrice: nb3PlazaHandlerFloatPtr(0.06)},
				{TierLabel: "4K", PerRequestPrice: nb3PlazaHandlerFloatPtr(0.12)},
				{TierLabel: " 8k ", PerRequestPrice: &orig8K},
			},
		}

		direct := resolveExplicitImageTierLegacy(p, "8K")
		require.NotNil(t, direct)
		require.InDelta(t, 0.35, *direct, 1e-9)
		*direct = 9.99
		require.InDelta(t, 0.35, orig8K, 1e-9, "returned pointer must be cloned from channel interval")

		group := &service.Group{ID: 33, Platform: service.PlatformGemini}
		ch := service.AvailableChannel{
			Status: service.StatusActive,
			Groups: []service.AvailableGroupRef{{ID: 33}},
			SupportedModels: []service.SupportedModel{{
				Name:     "gemini-nano-banana-3",
				Platform: service.PlatformGemini,
				Pricing:  p,
			}},
		}
		models := buildModelPlazaLegacyModels([]service.AvailableChannel{ch}, group, nil, nil)
		require.Len(t, models, 1)
		m := models[0]
		require.NotNil(t, m.ImageTiers)
		require.NotNil(t, m.ImageTiers.Price1K)
		require.NotNil(t, m.ImageTiers.Price2K)
		require.NotNil(t, m.ImageTiers.Price4K)
		require.NotNil(t, m.ImageTiers.Price8K)
		require.InDelta(t, 0.04, *m.ImageTiers.Price1K, 1e-9)
		require.InDelta(t, 0.06, *m.ImageTiers.Price2K, 1e-9)
		require.InDelta(t, 0.12, *m.ImageTiers.Price4K, 1e-9)
		require.InDelta(t, 0.35, *m.ImageTiers.Price8K, 1e-9)

		raw, err := json.Marshal(m)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"price_8k":0.35`)
	})

	t.Run("Review Focus #5: 8K-only $0.0 free tier preserved in DTO and JSON", func(t *testing.T) {
		p := &service.ChannelModelPricing{
			Platform:    service.PlatformGemini,
			BillingMode: service.BillingModeImage,
			Intervals: []service.PricingInterval{
				{TierLabel: "8K", PerRequestPrice: nb3PlazaHandlerFloatPtr(0.0)},
			},
		}

		// Must be treated as priced so channel dedup/wildcard never drops it.
		require.True(t, modelHasPricingLegacy(p))
		require.True(t, channelHasExplicitImagePriceLegacy(p))

		direct := resolveExplicitImageTierLegacy(p, "8K")
		require.NotNil(t, direct)
		require.InDelta(t, 0.0, *direct, 1e-9)

		group := &service.Group{ID: 33, Platform: service.PlatformGemini}
		// Include an earlier unpriced entry to verify the 8K-only $0.0 entry upgrades it.
		channels := []service.AvailableChannel{
			{
				Status: service.StatusActive,
				Groups: []service.AvailableGroupRef{{ID: 33}},
				SupportedModels: []service.SupportedModel{{
					Name:     "gemini-nano-banana-3",
					Platform: service.PlatformGemini,
					Pricing:  nil,
				}},
			},
			{
				Status: service.StatusActive,
				Groups: []service.AvailableGroupRef{{ID: 33}},
				SupportedModels: []service.SupportedModel{{
					Name:     "gemini-nano-banana-3",
					Platform: service.PlatformGemini,
					Pricing:  p,
				}},
			},
		}

		models := buildModelPlazaLegacyModels(channels, group, nil, nil)
		require.Len(t, models, 1)
		m := models[0]
		require.Equal(t, "gemini-nano-banana-3", m.Name)
		require.Equal(t, string(service.BillingModeImage), m.BillingMode)
		require.Nil(t, m.PerRequestPrice)
		require.NotNil(t, m.ImageTiers)
		require.Nil(t, m.ImageTiers.Price1K)
		require.Nil(t, m.ImageTiers.Price2K)
		require.Nil(t, m.ImageTiers.Price4K)
		require.NotNil(t, m.ImageTiers.Price8K, "explicit 8K $0.0 tier must not be dropped to nil")
		require.InDelta(t, 0.0, *m.ImageTiers.Price8K, 1e-9)

		// Verify serialized JSON explicitly contains `"price_8k":0` (not null, not omitted).
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"price_8k":0`)

		var decoded map[string]any
		require.NoError(t, json.Unmarshal(raw, &decoded))
		tiersObj, ok := decoded["image_tiers"].(map[string]any)
		require.True(t, ok, "image_tiers must be present in serialized JSON")
		v8k, exists := tiersObj["price_8k"]
		require.True(t, exists, "price_8k key must exist in JSON")
		require.Equal(t, float64(0), v8k, "price_8k must serialize as JSON number 0")
		require.Nil(t, tiersObj["price_1k"])
		require.Nil(t, tiersObj["price_2k"])
		require.Nil(t, tiersObj["price_4k"])

		// Wildcard expansion with 8K-only $0.0 also preserves price_8k == 0.0, even on quality-billing group.
		wildcardCh := service.AvailableChannel{
			Status: service.StatusActive,
			Groups: []service.AvailableGroupRef{{ID: 35}},
			ModelPricing: []service.ChannelModelPricing{{
				Platform:    service.PlatformGemini,
				Models:      []string{"gemini-nano-banana-*"},
				BillingMode: service.BillingModePerRequest,
				Intervals: []service.PricingInterval{
					{TierLabel: "8k", PerRequestPrice: nb3PlazaHandlerFloatPtr(0.0)},
				},
			}},
		}
		qualityGroup := &service.Group{
			ID:                  35,
			Platform:            service.PlatformGemini,
			ImageQualityBilling: true,
			ImagePriceLow:       nb3PlazaHandlerFloatPtr(0.03),
		}
		expanded := buildModelPlazaLegacyModels(
			[]service.AvailableChannel{wildcardCh},
			qualityGroup,
			[]string{"gemini-nano-banana-3"},
			nil,
		)
		require.Len(t, expanded, 1)
		require.NotNil(t, expanded[0].ImageTiers)
		require.NotNil(t, expanded[0].ImageTiers.Price8K)
		require.InDelta(t, 0.0, *expanded[0].ImageTiers.Price8K, 1e-9)
		require.Nil(t, expanded[0].ImageTiers.PriceLow)
	})

	t.Run("flat PerRequestPrice without 8K interval keeps price_8k nil", func(t *testing.T) {
		p := &service.ChannelModelPricing{
			Platform:        service.PlatformGemini,
			BillingMode:     service.BillingModePerRequest,
			PerRequestPrice: nb3PlazaHandlerFloatPtr(0.10),
			Intervals: []service.PricingInterval{
				// Even if an 8K interval exists with nil price, must not fall back to flat price.
				{TierLabel: "8K", PerRequestPrice: nil},
			},
		}
		require.Nil(t, resolveExplicitImageTierLegacy(p, "8K"))
		require.Nil(t, resolveExplicitImageTierLegacy(nil, "8K"))
		require.Nil(t, resolveExplicitImageTierLegacy(p, ""))

		group := &service.Group{
			ID:           33,
			Platform:     service.PlatformGemini,
			ImagePrice1K: nb3PlazaHandlerFloatPtr(0.05),
			ImagePrice2K: nb3PlazaHandlerFloatPtr(0.08),
			ImagePrice4K: nb3PlazaHandlerFloatPtr(0.15),
		}
		ch := service.AvailableChannel{
			Status: service.StatusActive,
			Groups: []service.AvailableGroupRef{{ID: 33}},
			SupportedModels: []service.SupportedModel{{
				Name:     "gemini-nano-banana-2.1",
				Platform: service.PlatformGemini,
				Pricing:  p,
			}},
		}

		models := buildModelPlazaLegacyModels([]service.AvailableChannel{ch}, group, nil, nil)
		require.Len(t, models, 1)
		m := models[0]
		require.NotNil(t, m.ImageTiers)
		require.InDelta(t, 0.10, *m.ImageTiers.Price1K, 1e-9)
		require.InDelta(t, 0.10, *m.ImageTiers.Price2K, 1e-9)
		require.InDelta(t, 0.10, *m.ImageTiers.Price4K, 1e-9)
		require.Nil(t, m.ImageTiers.Price8K, "flat PerRequestPrice must never fabricate price_8k")

		raw, err := json.Marshal(m)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"price_8k":null`)
	})

	// 上游 v0.2.31 起分组有 image_price_8k，且计费时优先于渠道 8K 区间；广场要展示实收的那个价。
	t.Run("group image_price_8k wins over channel 8K interval and shows without one", func(t *testing.T) {
		withInterval := &service.ChannelModelPricing{
			BillingMode: service.BillingModeImage,
			Intervals:   []service.PricingInterval{{TierLabel: "8K", PerRequestPrice: nb3PlazaHandlerFloatPtr(0.35)}},
		}
		flatOnly := &service.ChannelModelPricing{
			BillingMode:     service.BillingModeImage,
			PerRequestPrice: nb3PlazaHandlerFloatPtr(0.10),
		}
		group := &service.Group{ID: 33, Platform: service.PlatformGemini, ImagePrice8K: nb3PlazaHandlerFloatPtr(0.30)}
		for _, p := range []*service.ChannelModelPricing{withInterval, flatOnly} {
			m := toModelPlazaLegacyModel(service.SupportedModel{Name: "gemini-nano-banana-3", Platform: service.PlatformGemini, Pricing: p}, group)
			require.NotNil(t, m.ImageTiers.Price8K)
			require.InDelta(t, 0.30, *m.ImageTiers.Price8K, 1e-9)
			*m.ImageTiers.Price8K = 9.99
			require.InDelta(t, 0.30, *group.ImagePrice8K, 1e-9, "returned pointer must be cloned from the group")
		}
	})

	t.Run("looksLikeImageModelLegacy recognizes gemini-nano-banana-2.1 and gemini-nano-banana-3", func(t *testing.T) {
		require.True(t, looksLikeImageModelLegacy("gemini-nano-banana-2.1"))
		require.True(t, looksLikeImageModelLegacy("gemini-nano-banana-3"))
		require.True(t, looksLikeImageModelLegacy("  GEMINI-NANO-BANANA-3  "))
		require.True(t, looksLikeImageModelLegacy("gpt-image-2"))
		require.True(t, looksLikeImageModelLegacy("gemini-3-pro-image-preview"))
		require.False(t, looksLikeImageModelLegacy("gemini-2.5-pro"))
		require.False(t, looksLikeImageModelLegacy("gpt-5.4"))
		require.False(t, looksLikeImageModelLegacy("nano-banana"))

		// End-to-end: group with flat image prices + account models without channel pricing
		// should classify both nano-banana models as image billing with group 1K/2K/4K and nil 8K.
		group := &service.Group{
			ID:           33,
			Platform:     service.PlatformGemini,
			ImagePrice1K: nb3PlazaHandlerFloatPtr(0.04),
			ImagePrice2K: nb3PlazaHandlerFloatPtr(0.08),
			ImagePrice4K: nb3PlazaHandlerFloatPtr(0.16),
		}
		models := buildModelPlazaLegacyModels(nil, group, []string{"gemini-nano-banana-2.1", "gemini-nano-banana-3"}, nil)
		require.Len(t, models, 2)
		for _, m := range models {
			require.Equal(t, string(service.BillingModeImage), m.BillingMode, m.Name)
			require.NotNil(t, m.ImageTiers, m.Name)
			require.InDelta(t, 0.04, *m.ImageTiers.Price1K, 1e-9, m.Name)
			require.InDelta(t, 0.08, *m.ImageTiers.Price2K, 1e-9, m.Name)
			require.InDelta(t, 0.16, *m.ImageTiers.Price4K, 1e-9, m.Name)
			require.Nil(t, m.ImageTiers.Price8K, m.Name)
		}
	})
}
