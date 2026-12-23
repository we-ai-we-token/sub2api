//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 上游 v0.2.31 起共享分档函数认 8K（Interactions 链路依赖）。OpenAI / Grok 的 /v1/images 不跟，
// 见 openai_images_size_tier_fork_test.go。
func TestGeminiNB3_SharedClassifierFollowsUpstream8K(t *testing.T) {
	for _, size := range []string{"8K", "8k", "8192x8192", "10880x6120"} {
		tier, ok := ClassifyImageBillingTier(size)
		require.True(t, ok, size)
		require.Equal(t, ImageBillingSize8K, tier, size)
	}
	res := ResolveImageBillingSize("8K", nil)
	require.Equal(t, ImageBillingSize8K, res.BillingSize)
	require.Equal(t, ImageSizeSourceInput, res.Source)

	mixed := ResolveImageBillingSize("1024x1024", []string{"1024x1024", "3840x2160"})
	require.Equal(t, ImageBillingSize4K, mixed.BillingSize)
	require.Equal(t, ImageSizeSourceOutput, mixed.Source)
	require.Equal(t, map[string]int{"1K": 1, "4K": 1}, mixed.Breakdown)
}

func TestGeminiNB3_ClassifyGeminiImageBillingTier_All56OfficialSizes(t *testing.T) {
	// All 14 Google Nano Banana 3 aspect ratios x 4 resolution tiers = 56 official sizes.
	official56 := []struct {
		aspect string
		size   string
		want   string
	}{
		// 1:1
		{"1:1", "1024x1024", ImageBillingSize1K},
		{"1:1", "2048x2048", ImageBillingSize2K},
		{"1:1", "4096x4096", ImageBillingSize4K},
		{"1:1", "8192x8192", ImageBillingSize8K},
		// 2:3
		{"2:3", "848x1264", ImageBillingSize1K},
		{"2:3", "1696x2528", ImageBillingSize2K},
		{"2:3", "3392x5056", ImageBillingSize4K},
		{"2:3", "6784x10112", ImageBillingSize8K},
		// 3:2
		{"3:2", "1264x848", ImageBillingSize1K},
		{"3:2", "2528x1696", ImageBillingSize2K},
		{"3:2", "5056x3392", ImageBillingSize4K},
		{"3:2", "10112x6784", ImageBillingSize8K},
		// 3:4
		{"3:4", "896x1200", ImageBillingSize1K},
		{"3:4", "1752x2336", ImageBillingSize2K},
		{"3:4", "3504x4672", ImageBillingSize4K},
		{"3:4", "7008x9344", ImageBillingSize8K},
		// 4:3
		{"4:3", "1200x896", ImageBillingSize1K},
		{"4:3", "2336x1752", ImageBillingSize2K},
		{"4:3", "4672x3504", ImageBillingSize4K},
		{"4:3", "9344x7008", ImageBillingSize8K},
		// 4:5
		{"4:5", "928x1152", ImageBillingSize1K},
		{"4:5", "1856x2304", ImageBillingSize2K},
		{"4:5", "3712x4608", ImageBillingSize4K},
		{"4:5", "7424x9216", ImageBillingSize8K},
		// 5:4
		{"5:4", "1152x928", ImageBillingSize1K},
		{"5:4", "2304x1856", ImageBillingSize2K},
		{"5:4", "4608x3712", ImageBillingSize4K},
		{"5:4", "9216x7424", ImageBillingSize8K},
		// 9:16
		{"9:16", "756x1344", ImageBillingSize1K},
		{"9:16", "1530x2720", ImageBillingSize2K},
		{"9:16", "3060x5440", ImageBillingSize4K},
		{"9:16", "6120x10880", ImageBillingSize8K},
		// 16:9
		{"16:9", "1344x756", ImageBillingSize1K},
		{"16:9", "2720x1530", ImageBillingSize2K},
		{"16:9", "5440x3060", ImageBillingSize4K},
		{"16:9", "10880x6120", ImageBillingSize8K},
		// 21:9
		{"21:9", "1584x672", ImageBillingSize1K},
		{"21:9", "3168x1344", ImageBillingSize2K},
		{"21:9", "6336x2688", ImageBillingSize4K},
		{"21:9", "12672x5376", ImageBillingSize8K},
		// 1:4
		{"1:4", "512x2048", ImageBillingSize1K},
		{"1:4", "1024x4096", ImageBillingSize2K},
		{"1:4", "2048x8192", ImageBillingSize4K},
		{"1:4", "4096x16384", ImageBillingSize8K},
		// 4:1
		{"4:1", "2048x512", ImageBillingSize1K},
		{"4:1", "4096x1024", ImageBillingSize2K},
		{"4:1", "8192x2048", ImageBillingSize4K},
		{"4:1", "16384x4096", ImageBillingSize8K},
		// 1:8
		{"1:8", "352x2816", ImageBillingSize1K},
		{"1:8", "704x5632", ImageBillingSize2K},
		{"1:8", "1408x11264", ImageBillingSize4K},
		{"1:8", "2816x22528", ImageBillingSize8K},
		// 8:1
		{"8:1", "2816x352", ImageBillingSize1K},
		{"8:1", "5632x704", ImageBillingSize2K},
		{"8:1", "11264x1408", ImageBillingSize4K},
		{"8:1", "22528x2816", ImageBillingSize8K},
	}
	require.Len(t, official56, 56)

	for _, tt := range official56 {
		t.Run(tt.aspect+"_"+tt.size, func(t *testing.T) {
			got, ok := ClassifyGeminiImageBillingTier(tt.size)
			require.True(t, ok)
			require.Equal(t, tt.want, got)
		})
	}

	// Extra variants, UHD 8K, tier labels, thresholds, and overflow safety.
	extra := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{"8:1 4K alt 12288x1536", "12288x1536", ImageBillingSize4K, true},
		{"UHD 8K 7680x4320", "7680x4320", ImageBillingSize8K, true},
		{"tier label 1k", "1k", ImageBillingSize1K, true},
		{"tier label 1K", "1K", ImageBillingSize1K, true},
		{"tier label 2k", "2k", ImageBillingSize2K, true},
		{"tier label 2K", "2K", ImageBillingSize2K, true},
		{"tier label 4k", "4k", ImageBillingSize4K, true},
		{"tier label 4K", "4K", ImageBillingSize4K, true},
		{"tier label 8k", "8k", ImageBillingSize8K, true},
		{"tier label 8K", "8K", ImageBillingSize8K, true},
		{"tier label spaced 8k", " 8k ", ImageBillingSize8K, true},
		{"boundary 2M -> 1K", "2000x1000", ImageBillingSize1K, true},
		{"boundary >2M -> 2K", "2001x1000", ImageBillingSize2K, true},
		{"boundary 8.5M -> 2K", "2500x3400", ImageBillingSize2K, true},
		{"boundary >8.5M -> 4K", "2500x3401", ImageBillingSize4K, true},
		{"boundary <33M -> 4K", "33000x999", ImageBillingSize4K, true},
		{"boundary 33M -> 8K", "33000x1000", ImageBillingSize8K, true},
		{"huge dims no overflow -> 8K", "4000000000x4000000000", ImageBillingSize8K, true},
		{"empty", "", "", false},
		{"auto", "auto", "", false},
		{"invalid", "3K", "", false},
		{"zero dim", "0x1024", "", false},
	}
	for _, tt := range extra {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ClassifyGeminiImageBillingTier(tt.input)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.want, got)
		})
	}

	require.Equal(t, ImageBillingSize8K, NormalizeGeminiImageBillingTierOrDefault("8k"))
	require.Equal(t, ImageBillingSize8K, NormalizeGeminiImageBillingTierOrDefault("8K"))
	require.Equal(t, ImageBillingSize8K, NormalizeGeminiImageBillingTierOrDefault("8192x8192"))
	require.Equal(t, ImageBillingSize2K, NormalizeGeminiImageBillingTierOrDefault(""))
	require.Equal(t, ImageBillingSize2K, NormalizeGeminiImageBillingTierOrDefault("auto"))
	require.Equal(t, ImageBillingSize2K, NormalizeGeminiImageBillingTierOrDefault("unknown"))
}

func TestGeminiNB3_ResolveAndApplyResolution_Idempotent(t *testing.T) {
	t.Run("resolveGeminiImageBillingSize single tier", func(t *testing.T) {
		got := resolveGeminiImageBillingSize("8k", []string{"2336x1752", "2336x1752"})
		require.Equal(t, ImageBillingSize2K, got.BillingSize)
		require.Equal(t, "8k", got.InputSize)
		require.Equal(t, "2336x1752", got.OutputSize)
		require.Equal(t, ImageSizeSourceOutput, got.Source)
		require.Equal(t, map[string]int{ImageBillingSize2K: 2}, got.Breakdown)

		got8K := resolveGeminiImageBillingSize("", []string{"10880x6120"})
		require.Equal(t, ImageBillingSize8K, got8K.BillingSize)
		require.Equal(t, ImageSizeSourceOutput, got8K.Source)
		require.Equal(t, map[string]int{ImageBillingSize8K: 1}, got8K.Breakdown)
	})

	t.Run("resolveGeminiImageBillingSize mixed tiers", func(t *testing.T) {
		got := resolveGeminiImageBillingSize("8K", []string{"2336x1752", "11264x1408", "8192x8192"})
		require.Equal(t, ImageBillingSizeMixed, got.BillingSize)
		require.Equal(t, "8K", got.InputSize)
		require.Equal(t, "2336x1752", got.OutputSize)
		require.Equal(t, ImageSizeSourceOutput, got.Source)
		require.Equal(t, map[string]int{
			ImageBillingSize2K: 1,
			ImageBillingSize4K: 1,
			ImageBillingSize8K: 1,
		}, got.Breakdown)
		require.Equal(t, []string{ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K}, SortedImageBillingBreakdownKeys(got.Breakdown))
	})

	t.Run("resolveGeminiImageBillingSize fallbacks", func(t *testing.T) {
		fromInput := resolveGeminiImageBillingSize("8k", []string{"auto"})
		require.Equal(t, ImageBillingSize8K, fromInput.BillingSize)
		require.Equal(t, "8k", fromInput.InputSize)
		require.Equal(t, "auto", fromInput.OutputSize)
		require.Equal(t, ImageSizeSourceInput, fromInput.Source)
		require.Nil(t, fromInput.Breakdown)

		fromDefault := resolveGeminiImageBillingSize("", nil)
		require.Equal(t, ImageBillingSize2K, fromDefault.BillingSize)
		require.Equal(t, "", fromDefault.InputSize)
		require.Equal(t, "", fromDefault.OutputSize)
		require.Equal(t, ImageSizeSourceDefault, fromDefault.Source)
		require.Nil(t, fromDefault.Breakdown)
	})

	t.Run("ApplyForwardImageBillingResolution idempotent without corrupting ImageInputSize", func(t *testing.T) {
		result := &ForwardResult{
			ImageCount:           1,
			ImageSize:            ImageBillingSize2K,
			ImageInputSize:       "",
			ImageOutputSizes:     []string{"1024x1024"},
			ImageSizeByPixelArea: true,
		}
		ApplyForwardImageBillingResolution(result)
		require.Equal(t, ImageBillingSize1K, result.ImageSize)
		require.Equal(t, "", result.ImageInputSize)
		require.Equal(t, "1024x1024", result.ImageOutputSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize1K: 1}, result.ImageSizeBreakdown)

		firstSnapshot := *result
		ApplyForwardImageBillingResolution(result)
		require.Equal(t, firstSnapshot.ImageSize, result.ImageSize)
		require.Equal(t, firstSnapshot.ImageInputSize, result.ImageInputSize)
		require.Equal(t, firstSnapshot.ImageOutputSize, result.ImageOutputSize)
		require.Equal(t, firstSnapshot.ImageSizeSource, result.ImageSizeSource)
		require.Equal(t, firstSnapshot.ImageSizeBreakdown, result.ImageSizeBreakdown)
	})

	t.Run("ApplyOpenAIImageBillingResolution idempotent and pixel-area mixed", func(t *testing.T) {
		result := &OpenAIForwardResult{
			ImageCount:           2,
			ImageSize:            ImageBillingSize2K,
			ImageInputSize:       "",
			ImageOutputSizes:     []string{"2336x1752", "8192x8192"},
			ImageSizeByPixelArea: true,
		}
		ApplyOpenAIImageBillingResolution(result)
		require.Equal(t, ImageBillingSizeMixed, result.ImageSize)
		require.Equal(t, "", result.ImageInputSize)
		require.Equal(t, "2336x1752", result.ImageOutputSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize2K: 1, ImageBillingSize8K: 1}, result.ImageSizeBreakdown)

		firstSnapshot := *result
		ApplyOpenAIImageBillingResolution(result)
		require.Equal(t, firstSnapshot.ImageSize, result.ImageSize)
		require.Equal(t, firstSnapshot.ImageInputSize, result.ImageInputSize)
		require.Equal(t, firstSnapshot.ImageOutputSize, result.ImageOutputSize)
		require.Equal(t, firstSnapshot.ImageSizeSource, result.ImageSizeSource)
		require.Equal(t, firstSnapshot.ImageSizeBreakdown, result.ImageSizeBreakdown)
	})

	t.Run("ApplyOpenAIImageBillingResolution non-pixel-area preserves OpenAI highest-tier behavior", func(t *testing.T) {
		result := &OpenAIForwardResult{
			ImageCount:           2,
			ImageSize:            ImageBillingSize2K,
			ImageInputSize:       "",
			ImageOutputSizes:     []string{"1024x1024", "3840x2160"},
			ImageSizeByPixelArea: false,
		}
		ApplyOpenAIImageBillingResolution(result)
		require.Equal(t, ImageBillingSize4K, result.ImageSize)
		require.Equal(t, "", result.ImageInputSize)
		require.Equal(t, ImageSizeSourceOutput, result.ImageSizeSource)
		require.Equal(t, map[string]int{ImageBillingSize1K: 1, ImageBillingSize4K: 1}, result.ImageSizeBreakdown)

		ApplyOpenAIImageBillingResolution(result)
		require.Equal(t, ImageBillingSize4K, result.ImageSize)
		require.Equal(t, "", result.ImageInputSize)
	})
}

func TestGeminiNB3_ExtractGeminiImageInputSize(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "camelCase generationConfig.imageConfig.imageSize",
			body: `{"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`,
			want: "8K",
		},
		{
			name: "camelCase lowercase 8k with spaces",
			body: `{"generationConfig":{"imageConfig":{"imageSize":" 8k "}}}`,
			want: "8k",
		},
		{
			name: "mixed generationConfig.image_config.image_size",
			body: `{"generationConfig":{"image_config":{"image_size":"8k"}}}`,
			want: "8k",
		},
		{
			name: "snake_case generation_config.image_config.image_size",
			body: `{"generation_config":{"image_config":{"image_size":"8K"}}}`,
			want: "8K",
		},
		{
			name: "mixed generation_config.imageConfig.imageSize",
			body: `{"generation_config":{"imageConfig":{"imageSize":"8k"}}}`,
			want: "8k",
		},
		{
			name: "missing imageSize",
			body: `{"generationConfig":{"temperature":0.5}}`,
			want: "",
		},
		{
			name: "non-string imageSize ignored",
			body: `{"generationConfig":{"imageConfig":{"imageSize":8}}}`,
			want: "",
		},
		{
			name: "empty body",
			body: ``,
			want: "",
		},
		{
			name: "malformed json",
			body: `{"generationConfig":`,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, ExtractGeminiImageInputSize([]byte(tt.body)))
		})
	}
}

func TestGeminiNB3_GroupGetImagePrice_ReturnsNilFor8KAndMixed(t *testing.T) {
	p1, p2, p4 := 0.04, 0.06, 0.12
	g := &Group{
		ImagePrice1K: &p1,
		ImagePrice2K: &p2,
		ImagePrice4K: &p4,
	}

	require.Nil(t, g.GetImagePrice(ImageBillingSize8K))
	require.Nil(t, g.GetImagePrice(ImageBillingSizeMixed))
	require.Equal(t, &p1, g.GetImagePrice(ImageBillingSize1K))
	require.Equal(t, &p2, g.GetImagePrice(ImageBillingSize2K))
	require.Equal(t, &p4, g.GetImagePrice(ImageBillingSize4K))
}

func TestGeminiNB3_CalculatePerRequestCost_8KLookupAndSafeFallback(t *testing.T) {
	bs := &BillingService{}
	resolver := NewModelPricingResolver(&ChannelService{}, bs)

	ptrFloat := func(v float64) *float64 { return &v }
	ptrInt := func(v int) *int { return &v }

	t.Run("case-insensitive 8k exact match", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModeImage,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{TierLabel: "1K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: "8K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.35)},
			},
			DefaultPerRequestPrice: 0.08,
		}

		price, ok := resolver.LookupRequestTierPrice(resolved, "8k")
		require.True(t, ok)
		require.InDelta(t, 0.35, price, 1e-12)

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   2,
			SizeTier:       "8k",
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.70, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.70, cost.ActualCost, 1e-12)
	})

	t.Run("explicit $0 8K tier not overwritten by default or fallback", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModeImage,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{TierLabel: "4K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.12)},
				{TierLabel: "8K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.0)},
			},
			DefaultPerRequestPrice: 0.08,
		}

		price, ok := resolver.LookupRequestTierPrice(resolved, "8K")
		require.True(t, ok)
		require.InDelta(t, 0.0, price, 1e-12)

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			SizeTier:       "8K",
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.0, cost.TotalCost, 1e-12)
		require.InDelta(t, 0.0, cost.ActualCost, 1e-12)
	})

	t.Run("8K missing with DefaultPerRequestPrice hits default and never 1K", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModeImage,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{TierLabel: "1K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: "2K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.06)},
				{TierLabel: "4K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.12)},
			},
			DefaultPerRequestPrice: 0.08,
		}

		_, ctxMatched := resolver.LookupRequestTierPriceByContext(resolved, 500)
		require.False(t, ctxMatched)

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			SizeTier:       "8K",
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.08, cost.TotalCost, 1e-12)
	})

	t.Run("8K missing without DefaultPerRequestPrice falls back to 4K and never 0 or 1K", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModeImage,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{TierLabel: "1K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: "2K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.06)},
				{TierLabel: "4K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.12)},
			},
			DefaultPerRequestPrice: 0,
		}

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			SizeTier:       "8K",
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.12, cost.TotalCost, 1e-12)
	})

	t.Run("8K missing without 4K or default falls back to 2K then 1K", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModeImage,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{TierLabel: "1K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: "2K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.06)},
			},
		}

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			SizeTier:       "8k",
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.06, cost.TotalCost, 1e-12)
	})

	t.Run("pure context tiers with decorative labels still match by totalContextTokens", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModePerRequest,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{MinTokens: 0, MaxTokens: ptrInt(128000), TierLabel: "≤128K", PerRequestPrice: ptrFloat(0.05)},
				{MinTokens: 128000, MaxTokens: nil, TierLabel: ">128K", PerRequestPrice: ptrFloat(0.10)},
			},
			DefaultPerRequestPrice: 0.02,
		}

		p1, ok1 := resolver.LookupRequestTierPriceByContext(resolved, 50000)
		require.True(t, ok1)
		require.InDelta(t, 0.05, p1, 1e-12)

		p2, ok2 := resolver.LookupRequestTierPriceByContext(resolved, 200000)
		require.True(t, ok2)
		require.InDelta(t, 0.10, p2, 1e-12)

		cost1, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			Tokens:         UsageTokens{InputTokens: 50000},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.05, cost1.TotalCost, 1e-12)

		cost2, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			Tokens:         UsageTokens{InputTokens: 128001},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.10, cost2.TotalCost, 1e-12)
	})

	t.Run("unlabeled catch-all context tier still matches and explicit $0 is preserved", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModePerRequest,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{MinTokens: 0, MaxTokens: nil, TierLabel: "", PerRequestPrice: ptrFloat(0.0)},
			},
			DefaultPerRequestPrice: 0.05,
		}

		p, ok := resolver.LookupRequestTierPriceByContext(resolved, 500)
		require.True(t, ok)
		require.InDelta(t, 0.0, p, 1e-12)

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.0, cost.TotalCost, 1e-12)
	})

	t.Run("non-8K missing tier without default does not trigger 8K fallback", func(t *testing.T) {
		resolved := &ResolvedPricing{
			Mode:   BillingModeImage,
			Source: PricingSourceChannel,
			RequestTiers: []PricingInterval{
				{TierLabel: "1K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.04)},
				{TierLabel: "2K", MinTokens: 0, MaxTokens: nil, PerRequestPrice: ptrFloat(0.06)},
			},
			DefaultPerRequestPrice: 0,
		}

		cost, err := bs.calculatePerRequestCost(resolved, CostInput{
			RequestCount:   1,
			SizeTier:       ImageBillingSize4K,
			Tokens:         UsageTokens{InputTokens: 500},
			RateMultiplier: 1.0,
			Resolver:       resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.0, cost.TotalCost, 1e-12)
	})
}

// 上游 v0.2.31 给 NB3 内置了官方价表，8K 恰好是 4K 的 3 倍（二开原来的通用 6x 就是为了凑这个比例），
// 通用兜底倍率随之跟上游取 4x，只剩非 NB3 的模型名（如渠道别名）会用到。
func TestGeminiNB3_DefaultImagePriceFollowsUpstreamTable(t *testing.T) {
	bs := &BillingService{}

	for size, want := range map[string]float64{
		ImageBillingSize1K: 0.0336,
		ImageBillingSize2K: 0.0504,
		ImageBillingSize4K: 0.1130,
		ImageBillingSize8K: 0.3402,
		"8k":               0.3402,
	} {
		cost := bs.CalculateImageCost("gemini-nano-banana-3", size, 1, nil, 1.0)
		require.InDelta(t, want, cost.TotalCost, 1e-12, size)
		require.InDelta(t, want, cost.ActualCost, 1e-12, size)
	}
	require.InDelta(t, defaultImageGenerationPrice*4,
		bs.CalculateImageCost("nb3-alias", ImageBillingSize8K, 1, nil, 1.0).TotalCost, 1e-12)

	p1, p2, p4, p8 := 0.04, 0.06, 0.12, 0.30
	without8K := &ImagePriceConfig{Price1K: &p1, Price2K: &p2, Price4K: &p4}
	require.InDelta(t, 0.3402,
		bs.CalculateImageCost("gemini-nano-banana-3", ImageBillingSize8K, 1, without8K, 1.0).TotalCost, 1e-12,
		"分组没配 8K 价时不能拿 4K 价顶替")
	with8K := &ImagePriceConfig{Price1K: &p1, Price2K: &p2, Price4K: &p4, Price8K: &p8}
	require.InDelta(t, p8,
		bs.CalculateImageCost("gemini-nano-banana-3", ImageBillingSize8K, 1, with8K, 1.0).TotalCost, 1e-12)
}
