//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func nb3PlazaFloatPtr(v float64) *float64 { return &v }

func TestGeminiNB3_PlazaImageDisplayPricing_CaseInsensitiveAndKeeps8K(t *testing.T) {
	t.Run("case-insensitive 1k and explicit 8k preserved alongside group flat prices without mutating input", func(t *testing.T) {
		ch1K := 0.05
		ch8K := 0.35
		chFlat := 0.20
		orig := &ChannelModelPricing{
			Platform:        PlatformGemini,
			Models:          []string{"gemini-nano-banana-3"},
			BillingMode:     BillingModeImage,
			PerRequestPrice: &chFlat,
			Intervals: []PricingInterval{
				{TierLabel: " 1k ", PerRequestPrice: &ch1K},
				{TierLabel: " 8k ", PerRequestPrice: &ch8K},
			},
		}
		g := &Group{
			ID:           33,
			Platform:     PlatformGemini,
			ImagePrice2K: nb3PlazaFloatPtr(0.08),
			ImagePrice4K: nb3PlazaFloatPtr(0.15),
		}

		got := plazaImageDisplayPricing(orig, g)
		require.NotNil(t, got)
		require.NotSame(t, orig, got)
		require.Len(t, got.Intervals, 4)

		byTier := make(map[string]PricingInterval, len(got.Intervals))
		for _, iv := range got.Intervals {
			require.NotNil(t, iv.PerRequestPrice, "tier %s should have price", iv.TierLabel)
			byTier[iv.TierLabel] = iv
		}
		require.InDelta(t, 0.05, *byTier["1K"].PerRequestPrice, 1e-9, "1K should match channel lowercase '1k' rather than channel flat price")
		require.InDelta(t, 0.08, *byTier["2K"].PerRequestPrice, 1e-9, "2K should use group flat price")
		require.InDelta(t, 0.15, *byTier["4K"].PerRequestPrice, 1e-9, "4K should use group flat price")
		require.InDelta(t, 0.35, *byTier["8K"].PerRequestPrice, 1e-9, "8K should be preserved with canonical label")

		// Mutating returned clone must not mutate original channel pricing.
		*byTier["8K"].PerRequestPrice = 9.99
		require.InDelta(t, 0.35, ch8K, 1e-9)
		require.Len(t, orig.Intervals, 2)
		require.Equal(t, " 1k ", orig.Intervals[0].TierLabel)
		require.Equal(t, " 8k ", orig.Intervals[1].TierLabel)
	})

	t.Run("all three group flat prices still keep channel lowercase 8k", func(t *testing.T) {
		orig := &ChannelModelPricing{
			Platform:    PlatformGemini,
			Models:      []string{"gemini-nano-banana-3"},
			BillingMode: BillingModeImage,
			Intervals: []PricingInterval{
				{TierLabel: "1k", PerRequestPrice: nb3PlazaFloatPtr(0.04)},
				{TierLabel: "8k", PerRequestPrice: nb3PlazaFloatPtr(0.3402)},
			},
		}
		g := &Group{
			ID:           33,
			Platform:     PlatformGemini,
			ImagePrice1K: nb3PlazaFloatPtr(0.03),
			ImagePrice2K: nb3PlazaFloatPtr(0.06),
			ImagePrice4K: nb3PlazaFloatPtr(0.12),
		}

		got := plazaImageDisplayPricing(orig, g)
		require.NotNil(t, got)
		require.Len(t, got.Intervals, 4)

		tierPrices := map[string]float64{}
		for _, iv := range got.Intervals {
			require.NotNil(t, iv.PerRequestPrice)
			tierPrices[iv.TierLabel] = *iv.PerRequestPrice
		}
		require.InDelta(t, 0.03, tierPrices["1K"], 1e-9)
		require.InDelta(t, 0.06, tierPrices["2K"], 1e-9)
		require.InDelta(t, 0.12, tierPrices["4K"], 1e-9)
		require.InDelta(t, 0.3402, tierPrices["8K"], 1e-9)
	})

	t.Run("unconfigured 8K stays absent and never falls back to channel flat price", func(t *testing.T) {
		orig := &ChannelModelPricing{
			Platform:        PlatformGemini,
			Models:          []string{"gemini-nano-banana-2.1"},
			BillingMode:     BillingModeImage,
			PerRequestPrice: nb3PlazaFloatPtr(0.10),
			Intervals: []PricingInterval{
				{TierLabel: "4k", PerRequestPrice: nb3PlazaFloatPtr(0.25)},
				// An 8K interval with nil PerRequestPrice must NOT fall back to flat PerRequestPrice.
				{TierLabel: "8K", PerRequestPrice: nil},
			},
		}
		g := &Group{
			ID:           33,
			Platform:     PlatformGemini,
			ImagePrice1K: nb3PlazaFloatPtr(0.02),
		}

		got := plazaImageDisplayPricing(orig, g)
		require.NotNil(t, got)
		require.Len(t, got.Intervals, 3)

		tierPrices := map[string]float64{}
		for _, iv := range got.Intervals {
			require.NotNil(t, iv.PerRequestPrice)
			tierPrices[iv.TierLabel] = *iv.PerRequestPrice
		}
		require.InDelta(t, 0.02, tierPrices["1K"], 1e-9)
		require.InDelta(t, 0.10, tierPrices["2K"], 1e-9)
		require.InDelta(t, 0.25, tierPrices["4K"], 1e-9)
		_, has8K := tierPrices["8K"]
		require.False(t, has8K, "model without explicit 8K price must not synthesize 8K")
	})

	t.Run("8K-only $0.0 free tier preserved with or without group flat image price", func(t *testing.T) {
		orig := &ChannelModelPricing{
			Platform:    PlatformGemini,
			Models:      []string{"gemini-nano-banana-3"},
			BillingMode: BillingModeImage,
			Intervals: []PricingInterval{
				{TierLabel: "8k", PerRequestPrice: nb3PlazaFloatPtr(0.0)},
			},
		}

		// Case A: group has NO flat image price -> original 8K $0.0 interval preserved intact.
		groupPlain := &Group{ID: 33, Platform: PlatformGemini}
		gotPlain := plazaImageDisplayPricing(orig, groupPlain)
		require.NotNil(t, gotPlain)
		require.Len(t, gotPlain.Intervals, 1)
		require.NotNil(t, gotPlain.Intervals[0].PerRequestPrice)
		require.InDelta(t, 0.0, *gotPlain.Intervals[0].PerRequestPrice, 1e-9)

		// Case B: group HAS flat 1K price -> 1K synthesized AND explicit 8K $0.0 preserved.
		groupWith1K := &Group{ID: 34, Platform: PlatformGemini, ImagePrice1K: nb3PlazaFloatPtr(0.05)}
		gotWith1K := plazaImageDisplayPricing(orig, groupWith1K)
		require.NotNil(t, gotWith1K)
		require.Len(t, gotWith1K.Intervals, 2)
		tierPrices := map[string]float64{}
		for _, iv := range gotWith1K.Intervals {
			require.NotNil(t, iv.PerRequestPrice)
			tierPrices[iv.TierLabel] = *iv.PerRequestPrice
		}
		require.InDelta(t, 0.05, tierPrices["1K"], 1e-9)
		price8K, ok := tierPrices["8K"]
		require.True(t, ok, "explicit 8K $0.0 tier must not be dropped")
		require.InDelta(t, 0.0, price8K, 1e-9)
	})

	t.Run("ListGroups end-to-end keeps 8K for nb3 and omits 8K for non-8K model", func(t *testing.T) {
		channels := []Channel{{
			ID:       12,
			Name:     "as-banana",
			Status:   StatusActive,
			GroupIDs: []int64{33},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:    PlatformGemini,
					Models:      []string{"gemini-nano-banana-3"},
					BillingMode: BillingModeImage,
					Intervals: []PricingInterval{
						{TierLabel: "1k", PerRequestPrice: nb3PlazaFloatPtr(0.04)},
						{TierLabel: "8k", PerRequestPrice: nb3PlazaFloatPtr(0.35)},
					},
				},
				{
					Platform:        PlatformGemini,
					Models:          []string{"gemini-nano-banana-2.1"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: nb3PlazaFloatPtr(0.10),
				},
			},
		}}
		groups := []Group{{
			ID:             33,
			Name:           "gemini-img",
			Platform:       PlatformGemini,
			RateMultiplier: 1,
			ImagePrice2K:   nb3PlazaFloatPtr(0.07),
			ImagePrice4K:   nb3PlazaFloatPtr(0.14),
		}}

		svc := newPlazaService(channels, groups, nil)
		out, err := svc.ListGroups(context.Background())
		require.NoError(t, err)
		require.Len(t, out, 1)

		byModel := plazaModelsByName(out[0].Models)
		nb3 := byModel["gemini-nano-banana-3"].Pricing
		require.NotNil(t, nb3)
		nb3Tiers := map[string]float64{}
		for _, iv := range nb3.Intervals {
			require.NotNil(t, iv.PerRequestPrice)
			nb3Tiers[iv.TierLabel] = *iv.PerRequestPrice
		}
		require.InDelta(t, 0.04, nb3Tiers["1K"], 1e-9)
		require.InDelta(t, 0.07, nb3Tiers["2K"], 1e-9)
		require.InDelta(t, 0.14, nb3Tiers["4K"], 1e-9)
		require.InDelta(t, 0.35, nb3Tiers["8K"], 1e-9)

		nb21 := byModel["gemini-nano-banana-2.1"].Pricing
		require.NotNil(t, nb21)
		nb21Tiers := map[string]float64{}
		for _, iv := range nb21.Intervals {
			require.NotNil(t, iv.PerRequestPrice)
			nb21Tiers[iv.TierLabel] = *iv.PerRequestPrice
		}
		require.Len(t, nb21Tiers, 3)
		_, nb21Has8K := nb21Tiers["8K"]
		require.False(t, nb21Has8K)
	})

	t.Run("ListGroups with billingService preserves 8K-only $0.0 free tier", func(t *testing.T) {
		channels := []Channel{{
			ID:       12,
			Name:     "as-banana",
			Status:   StatusActive,
			GroupIDs: []int64{33, 34},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformGemini,
				Models:      []string{"gemini-nano-banana-3"},
				BillingMode: BillingModeImage,
				Intervals: []PricingInterval{
					{TierLabel: "8k", PerRequestPrice: nb3PlazaFloatPtr(0.0)},
				},
			}},
		}}
		groups := []Group{
			{ID: 33, Name: "g-plain", Platform: PlatformGemini, RateMultiplier: 1},
			{ID: 34, Name: "g-with-1k", Platform: PlatformGemini, RateMultiplier: 1, ImagePrice1K: nb3PlazaFloatPtr(0.05)},
		}
		svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{33: PlatformGemini, 34: PlatformGemini}, nil)
		out, err := svc.ListGroups(context.Background())
		require.NoError(t, err)
		require.Len(t, out, 2)

		byGroup := map[string]PlazaGroup{}
		for _, g := range out {
			byGroup[g.Name] = g
		}

		plainPricing := byGroup["g-plain"].Models[0].Pricing
		require.NotNil(t, plainPricing)
		require.Len(t, plainPricing.Intervals, 1)
		require.NotNil(t, plainPricing.Intervals[0].PerRequestPrice)
		require.InDelta(t, 0.0, *plainPricing.Intervals[0].PerRequestPrice, 1e-9)

		with1KPricing := byGroup["g-with-1k"].Models[0].Pricing
		require.NotNil(t, with1KPricing)
		require.Len(t, with1KPricing.Intervals, 2)
		tierPrices := map[string]float64{}
		for _, iv := range with1KPricing.Intervals {
			require.NotNil(t, iv.PerRequestPrice)
			tierPrices[iv.TierLabel] = *iv.PerRequestPrice
		}
		require.InDelta(t, 0.05, tierPrices["1K"], 1e-9)
		p8k, ok := tierPrices["8K"]
		require.True(t, ok)
		require.InDelta(t, 0.0, p8k, 1e-9)
	})
}
