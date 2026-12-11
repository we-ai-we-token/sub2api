package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

const (
	geminiImageAreaMax1K int64 = 2_000_000
	geminiImageAreaMax2K int64 = 8_500_000
	geminiImageAreaMin8K int64 = 33_000_000
)

// ClassifyGeminiImageBillingTier 按 Google 官方总像素面积定义将 Gemini 图片尺寸归档到 1K/2K/4K/8K。
// 共享 ClassifyImageBillingTier 保持 3 档长边口径不动，避免影响 OpenAI/Grok/Antigravity。
func ClassifyGeminiImageBillingTier(size string) (string, bool) {
	trimmed := strings.TrimSpace(size)
	switch strings.ToLower(trimmed) {
	case "", "auto":
		return "", false
	case "1k":
		return ImageBillingSize1K, true
	case "2k":
		return ImageBillingSize2K, true
	case "4k":
		return ImageBillingSize4K, true
	case "8k":
		return ImageBillingSize8K, true
	}

	width, height, ok := parseImageBillingDimensions(trimmed)
	if !ok {
		return "", false
	}

	// 先用除法判断是否达到 8K 面积门槛，避免极端宽高相乘发生 int64 溢出。
	w, h := int64(width), int64(height)
	if w > (geminiImageAreaMin8K-1)/h {
		return ImageBillingSize8K, true
	}

	area := w * h
	switch {
	case area <= geminiImageAreaMax1K:
		return ImageBillingSize1K, true
	case area <= geminiImageAreaMax2K:
		return ImageBillingSize2K, true
	default:
		return ImageBillingSize4K, true
	}
}

// NormalizeGeminiImageBillingTierOrDefault 将 Gemini 图片尺寸归一化为 1K/2K/4K/8K，无效时回落 2K。
func NormalizeGeminiImageBillingTierOrDefault(size string) string {
	if tier, ok := ClassifyGeminiImageBillingTier(size); ok {
		return tier
	}
	return ImageBillingSize2K
}

// resolveGeminiImageBillingSize 解析 Gemini 图片计费档位：
// 输出含单一档位时落该档（output）；含多个档位时落 mixed（output）；无有效输出时回落输入（input）或默认 2K（default）。
func resolveGeminiImageBillingSize(inputSize string, outputSizes []string) ImageBillingSizeResolution {
	inputSize = strings.TrimSpace(inputSize)
	outputSizes = compactTrimmedStrings(outputSizes)

	breakdown := map[string]int{}
	outputSize := firstDisplayImageOutputSize(outputSizes)
	for _, output := range outputSizes {
		tier, ok := ClassifyGeminiImageBillingTier(output)
		if !ok {
			continue
		}
		breakdown[tier]++
	}

	normalizedBreakdown := normalizeImageSizeBreakdown(breakdown)
	if len(normalizedBreakdown) == 1 {
		for tier := range normalizedBreakdown {
			return ImageBillingSizeResolution{
				BillingSize: tier,
				InputSize:   inputSize,
				OutputSize:  outputSize,
				Source:      ImageSizeSourceOutput,
				Breakdown:   normalizedBreakdown,
			}
		}
	}
	if len(normalizedBreakdown) > 1 {
		return ImageBillingSizeResolution{
			BillingSize: ImageBillingSizeMixed,
			InputSize:   inputSize,
			OutputSize:  outputSize,
			Source:      ImageSizeSourceOutput,
			Breakdown:   normalizedBreakdown,
		}
	}

	if tier, ok := ClassifyGeminiImageBillingTier(inputSize); ok {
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

// ExtractGeminiImageInputSize 用 gjson 零反序列化提取 Gemini 请求体中的 imageSize（兼容 camelCase 与 snake_case）。
func ExtractGeminiImageInputSize(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	type nestedPaths struct {
		genKey string
		paths  []string
	}
	candidates := []nestedPaths{
		{
			genKey: "generationConfig",
			paths: []string{
				"imageConfig.imageSize",
				"imageConfig.image_size",
				"image_config.image_size",
				"image_config.imageSize",
			},
		},
		{
			genKey: "generation_config",
			paths: []string{
				"image_config.image_size",
				"image_config.imageSize",
				"imageConfig.imageSize",
				"imageConfig.image_size",
			},
		},
	}
	for _, candidate := range candidates {
		genCfg := gjson.GetBytes(body, candidate.genKey)
		if !genCfg.IsObject() {
			continue
		}
		for _, subPath := range candidate.paths {
			res := genCfg.Get(subPath)
			if res.Type == gjson.String {
				if trimmed := strings.TrimSpace(res.String()); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}
