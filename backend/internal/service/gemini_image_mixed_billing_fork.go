package service

var (
	geminiImageBillingTierOrder     = [...]string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K}
	geminiImageBillingTierOrderDesc = [...]string{ImageBillingSize8K, ImageBillingSize4K, ImageBillingSize2K, ImageBillingSize1K}
)

type geminiTierCount struct {
	Tier  string
	Count int
}

// highestImageTierInBreakdown 仅在 8K -> 4K -> 2K -> 1K 白名单内返回 breakdown 中最高的正计数档位，默认 2K。
func highestImageTierInBreakdown(breakdown map[string]int) string {
	for _, tier := range geminiImageBillingTierOrderDesc {
		if breakdown[tier] > 0 {
			return tier
		}
	}
	return ImageBillingSize2K
}

// geminiMixedImageTierCounts 按 1K/2K/4K/8K 白名单将混合档位 breakdown 展开为确定性顺序的档位计数列表，
// 并保证返回项的总张数严格等于 resultImageCount。
// 当白名单总和 <= 0 或大于 resultImageCount 时返回 (nil, false)，由调用方退回最高档 × resultImageCount。
func geminiMixedImageTierCounts(resultImageCount int, inputSize string, breakdown map[string]int) ([]geminiTierCount, bool) {
	if resultImageCount <= 0 {
		return nil, false
	}

	counts := make(map[string]int, len(geminiImageBillingTierOrder))
	breakdownSum := 0
	for _, tier := range geminiImageBillingTierOrder {
		if c := breakdown[tier]; c > 0 {
			counts[tier] = c
			breakdownSum += c
		}
	}
	if breakdownSum <= 0 || breakdownSum > resultImageCount {
		return nil, false
	}

	if rem := resultImageCount - breakdownSum; rem > 0 {
		fallbackTier, ok := ClassifyGeminiImageBillingTier(inputSize)
		if !ok {
			fallbackTier = highestImageTierInBreakdown(breakdown)
		}
		counts[fallbackTier] += rem
	}

	out := make([]geminiTierCount, 0, len(counts))
	for _, tier := range geminiImageBillingTierOrder {
		if c := counts[tier]; c > 0 {
			out = append(out, geminiTierCount{Tier: tier, Count: c})
		}
	}
	return out, true
}

// geminiMixedAllTiersHaveGroupFlatImagePrice 检查混合档位计划中的每个正计数档位是否均配置了分组平铺图片价。
func geminiMixedAllTiersHaveGroupFlatImagePrice(apiKey *APIKey, plan []geminiTierCount) bool {
	if len(plan) == 0 {
		return false
	}
	for _, entry := range plan {
		if entry.Count <= 0 {
			continue
		}
		if !apiKeyHasConfiguredImagePrice(apiKey, entry.Tier) {
			return false
		}
	}
	return true
}

// sumGeminiMixedImageCosts 对混合档位计划逐档计价并累加 TotalCost / ActualCost，
// 保留首个非空子项的 BillingMode（全为空时默认 image）。
func sumGeminiMixedImageCosts(
	plan []geminiTierCount,
	calcSingleTier func(tier string, count int) *CostBreakdown,
) *CostBreakdown {
	total := &CostBreakdown{}
	for _, entry := range plan {
		if entry.Count <= 0 {
			continue
		}
		sub := calcSingleTier(entry.Tier, entry.Count)
		if sub == nil {
			continue
		}
		if total.BillingMode == "" && sub.BillingMode != "" {
			total.BillingMode = sub.BillingMode
		}
		total.TotalCost += sub.TotalCost
		total.ActualCost += sub.ActualCost
	}
	if total.BillingMode == "" {
		total.BillingMode = string(BillingModeImage)
	}
	return total
}
