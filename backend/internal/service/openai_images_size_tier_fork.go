package service

import "strings"

// 二开：OpenAI / Grok 的 /v1/images 链路保持 1K/2K/4K 三档口径。
//
// 上游 v0.2.31（cc46dee39）给共享的 ClassifyImageBillingTier 加了 8K：认 "8K" 标签，长边超过 4096
// 也从 4K 变成 8K。共享函数跟上游一致（Interactions 链路靠它识别 8K），但直接用在 /v1/images 上会：
//   - 把 Gemini 系模型的 4K 图判成 8K（16:9 的 4K 就是 5440x3060，8:1 是 12288x1536），分组只配了
//     image_price_4k 时计价掉到内置 8K 默认价；
//   - 让限定了尺寸档位的账号（openai_image_size_tiers 只有 1K/2K/4K）接不到这类请求。
//
// 所以选号（openai_image_size_routing.go 三处）、解析（openai_images.go 的 SizeTier）和计费归档
// （ApplyOpenAIImageBillingResolution）都改用这里的函数，结果与合并前逐个相同。
// Gemini 分组的 /v1/images 与 /v1beta 按像素面积分档，走 ClassifyGeminiImageBillingTier，不经过这里。

// classifyOpenAIImagesBillingTier 等价于 v0.2.30 的 ClassifyImageBillingTier。
func classifyOpenAIImagesBillingTier(size string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(size), ImageBillingSize8K) {
		return "", false
	}
	tier, ok := ClassifyImageBillingTier(size)
	if ok && tier == ImageBillingSize8K {
		return ImageBillingSize4K, true
	}
	return tier, ok
}

func normalizeOpenAIImagesBillingTierOrDefault(size string) string {
	if tier, ok := classifyOpenAIImagesBillingTier(size); ok {
		return tier
	}
	return ImageBillingSize2K
}

// resolveOpenAIImagesBillingSize 与 ResolveImageBillingSize 同构，只把分档函数换成三档口径。
func resolveOpenAIImagesBillingSize(inputSize string, outputSizes []string) ImageBillingSizeResolution {
	inputSize = strings.TrimSpace(inputSize)
	outputSizes = compactTrimmedStrings(outputSizes)

	breakdown := map[string]int{}
	outputSize := firstDisplayImageOutputSize(outputSizes)
	outputTier := ""
	for _, output := range outputSizes {
		tier, ok := classifyOpenAIImagesBillingTier(output)
		if !ok {
			continue
		}
		breakdown[tier]++
		if imageTierRank(tier) > imageTierRank(outputTier) {
			outputTier = tier
		}
	}
	if outputTier != "" {
		return ImageBillingSizeResolution{
			BillingSize: outputTier,
			InputSize:   inputSize,
			OutputSize:  outputSize,
			Source:      ImageSizeSourceOutput,
			Breakdown:   normalizeImageSizeBreakdown(breakdown),
		}
	}

	if tier, ok := classifyOpenAIImagesBillingTier(inputSize); ok {
		return ImageBillingSizeResolution{
			BillingSize: tier,
			InputSize:   inputSize,
			OutputSize:  outputSize,
			Source:      ImageSizeSourceInput,
		}
	}

	return ImageBillingSizeResolution{
		BillingSize: ImageBillingSize2K,
		InputSize:   inputSize,
		OutputSize:  outputSize,
		Source:      ImageSizeSourceDefault,
	}
}
