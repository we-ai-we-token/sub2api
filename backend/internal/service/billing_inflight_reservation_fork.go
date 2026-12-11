package service

import (
	"context"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

// inflightAllow8K 判断本次在途预留估算是否允许启用 Gemini 8K 防高估路径。
// 遵循 ForcePlatform > ResolvedTargetPlatform > Group.Platform 优先级：
//   - !req.ImageAllow8K 时恒为 false；
//   - 命中 Antigravity（或任意非 Gemini 具体平台，如 /antigravity/v1beta/models/* 的
//     ForcePlatform=antigravity、composite 路由至 Antigravity 的 ResolvedTargetPlatform、
//     或 Group.Platform=antigravity）时返回 false，确保 100% 走改前 maxPerRequestPrice
//     与 3 档估算，维持零行为变化；
//   - 仅有效平台为 Gemini（或未指定任何平台信息时信任显式 ImageAllow8K）返回 true。
func inflightAllow8K(ctx context.Context, apiKey *APIKey, req InflightEstimateRequest) bool {
	if !req.ImageAllow8K {
		return false
	}
	if ctx != nil {
		if forcePlatform, ok := ctx.Value(ctxkey.ForcePlatform).(string); ok {
			if fp := strings.TrimSpace(forcePlatform); fp != "" {
				return fp == PlatformGemini
			}
		}
		if resolved, ok := ResolvedTargetPlatformFromContext(ctx); ok {
			return resolved == PlatformGemini
		}
	}
	if apiKey != nil && apiKey.Group != nil {
		if gp := strings.TrimSpace(apiKey.Group.Platform); gp != "" {
			return gp == PlatformGemini
		}
	}
	return true
}

// inflightSliceHasPerRequestImagePrice 检查当前候选模型切片中是否存在任一模型
// 命中按次/按图渠道或分组逐模型定价（且单价 > 0）。
// 仅在 req.ImageAllow8K && req.Kind == InflightEstimateImage 时生效，用于让同一候选切片内
// 未配置渠道价的兄弟别名（如正向别名 nb3-alias -> gemini-nano-banana-3 或反向别名
// gemini-nano-banana-3 -> custom-upstream-nb3）同样套用 onlyConfigured 守卫，
// 防止兄弟候选回落至内置默认图价（$0.268 / $0.804）或 LiteLLM token 估算反超渠道价。
func (d inflightEstimateDeps) inflightSliceHasPerRequestImagePrice(ctx context.Context, apiKey *APIKey, models []string, req InflightEstimateRequest) bool {
	if !req.ImageAllow8K || req.Kind != InflightEstimateImage || d.resolver == nil || len(models) == 0 {
		return false
	}
	for _, m := range models {
		in := PricingInput{Model: m}
		if apiKey != nil {
			in.GroupID = apiKey.GroupID
			in.Group = apiKey.Group
		}
		resolved := d.resolver.Resolve(ctx, in)
		if resolved == nil {
			continue
		}
		if resolved.Mode != BillingModePerRequest && resolved.Mode != BillingModeImage && resolved.Mode != BillingModeVideo {
			continue
		}
		if inflightPerRequestPrice(d.resolver, resolved, req) > 0 {
			return true
		}
	}
	return false
}

// inflightImageEstimateTiers 返回在途预留估算图片成本时要遍历的价格档（取其中最高价）。
//
// 上游只遍历 1K/2K/4K 尺寸档。二开的 OpenAI 分组启用按质量计费后，计费改按
// low/medium/high 查价、跳过分组尺寸档价（见 resolveOpenAIGroupImageBillingDecision），
// 估算必须同口径，否则质量价永远进不了估算：低质量被按默认 4K 价高估、误拒低余额
// 用户的并发请求，自定义高价又被低估。请求显式指定质量时只估那一档（xhigh/max 收敛
// 到 high，与计费一致）；未指定或 auto 时计费质量由上游响应决定，取三档最高价。
//
// 当 allow8K 为 true（仅 Gemini 生图入口）且未开启质量计费时，仅在请求尺寸明确落入
// 8K 档位时返回 ["8K"]，避免把 1K/2K/4K 请求拉高到 8K 默认价，也避免分组 4K 平铺价
// 干扰显式 8K 估算。
func inflightImageEstimateTiers(apiKey *APIKey, requestedQuality, requestedImageSize string, allow8K bool) []string {
	if !isOpenAIGroupImageQualityBillingEnabled(apiKey) {
		if allow8K {
			if tier, ok := ClassifyGeminiImageBillingTier(requestedImageSize); ok && tier == ImageBillingSize8K {
				return []string{ImageBillingSize8K}
			}
		}
		return []string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K}
	}
	if quality := NormalizeOpenAIImageQualityOrEmpty(requestedQuality); quality != "" {
		return []string{ImageQualityBillingTier(quality)}
	}
	return []string{OpenAIImageQualityLow, OpenAIImageQualityMedium, OpenAIImageQualityHigh}
}

// inflightPerRequestPrice 在途预留估算按次/图片渠道单价：
//   - !req.ImageAllow8K 时 100% 退回上游 maxPerRequestPrice，保证 OpenAI/Grok/Antigravity 零变化；
//   - req.ImageAllow8K 且为图片分档模式时，按请求尺寸精确查档（未传或非合法尺寸时取排除 8K 后的上限，
//     防止配置渠道 8K 高价后把 1K/2K/4K 正常请求全按 8K 冻结）。
func inflightPerRequestPrice(resolver *ModelPricingResolver, resolved *ResolvedPricing, req InflightEstimateRequest) float64 {
	if resolved == nil {
		return 0
	}
	if !req.ImageAllow8K {
		return maxPerRequestPrice(resolved)
	}
	if resolved.Mode != BillingModeImage && (resolved.Mode != BillingModePerRequest || !hasImageSizeTierLabels(resolved)) {
		return maxPerRequestPrice(resolved)
	}
	if resolver == nil {
		var fallback ModelPricingResolver
		resolver = &fallback
	}

	if tier, ok := ClassifyGeminiImageBillingTier(req.ImageSize); ok {
		if price, found := resolver.LookupRequestTierPrice(resolved, tier); found {
			return price
		}
		if resolved.DefaultPerRequestPrice > 0 {
			return resolved.DefaultPerRequestPrice
		}
		if tier == ImageBillingSize8K {
			for _, fallbackTier := range []string{ImageBillingSize4K, ImageBillingSize2K, ImageBillingSize1K} {
				if price, found := resolver.LookupRequestTierPrice(resolved, fallbackTier); found {
					return price
				}
			}
		}
		return maxPerRequestPriceExcluding8K(resolved)
	}
	return maxPerRequestPriceExcluding8K(resolved)
}

func hasImageSizeTierLabels(resolved *ResolvedPricing) bool {
	if resolved == nil {
		return false
	}
	for _, tier := range resolved.RequestTiers {
		switch strings.ToLower(strings.TrimSpace(tier.TierLabel)) {
		case "1k", "2k", "4k", "8k":
			return true
		}
	}
	return false
}

func maxPerRequestPriceExcluding8K(resolved *ResolvedPricing) float64 {
	if resolved == nil {
		return 0
	}
	p := resolved.DefaultPerRequestPrice
	for _, tier := range resolved.RequestTiers {
		if strings.EqualFold(strings.TrimSpace(tier.TierLabel), ImageBillingSize8K) {
			continue
		}
		if tier.PerRequestPrice != nil && *tier.PerRequestPrice > p {
			p = *tier.PerRequestPrice
		}
	}
	return p
}
