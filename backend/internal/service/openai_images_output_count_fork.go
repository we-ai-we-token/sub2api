package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// 二开：OpenAI / Gemini 分组 /v1/images 的计张、以及「一张图都没数到」时的计费保持合并前。
//
// 上游 v0.2.33 改了两处共享的计张 / 计费：
//
//   - 3b3d5e74b：openAIImageOutputCounter 过滤部分图的判据。合并前是「图片条目原文里出现 partial_image 就跳过」，
//     合并后看 type / status / partial_image_b64 这些字段。差别出在成品条目上：带 status=generating /
//     in_progress 的从计 1 张变成不计；原文里出现 partial_image 字样（回显 partial_images 参数、改写后的提示词里
//     提到）的从不计变成计 1 张。判据作用于流式的完成事件，以及 JSON 响应里的 output[] / response.output[]，
//     data[] 里的图不经过它。直调流式出口还靠张数判断有没有出图，数到 0 张会在图后面补一帧 error 且不计费。
//     官方 Images 接口的返回没有这些形态，中转可能有。
//   - 918cbacda / 3b3d5e74b：零图免单。价卡按图片计费、一张图都没数到时，从收 1 张变成 0 元。生图里只有
//     API Key 流式出口会带着 0 张的结果去计费：只回错误事件、空流、部分图之后断流、没有 type 的扁平行。
//
// 按「生图链路既有行为逐字节保持」（包括计费），/v1/images 保持合并前口径，其余链路跟随上游。
//
// /v1/images 里用到共享计数器的出口只有下面三个函数，都改用 newOpenAIImagesOutputCounter（按调用图从 Images /
// GeminiImages 两个入口核对过）：
//   - openai_images.go handleOpenAIImagesStreamingResponse：API Key 流式与直调流式，上游回 JSON 时的兜底也在里面；
//   - openai_images.go handleOpenAIImagesNonStreamingResponse：API Key 非流式，以及请求带 stream=true、上游却回 JSON；
//   - gemini_images_passthrough_fork.go：没有 data[] 时的张数与尺寸，以及 data[] 与 output[] 并存时的 output[]。
//
// codex images 端点（流式 / 非流式）、Responses 桥（流式 / 非流式）、直调非流式各自数图，不经过共享计数器。
// Grok 分组的 /v1/images（grok_media.go）跟随上游。
//
// 另有两处 hook：
//   - image_output_accounting.go addImageOutputItem 过滤部分图的那一行（配合计数器上的 legacyPartialFilter 字段）；
//   - openai_gateway_usage.go calculateOpenAIRecordUsageTokenCostForResult 取 imageCountUnmeasured 的那一行：
//     /v1/images 的结果（ImageEndpoint）当作「张数未知」，上游对这种结果本来就照旧收 1 张。
//
// 想让生图跟随上游：计张删掉 newOpenAIImagesOutputCounter 里设 legacyPartialFilter 的那一行，零图计费删掉
// || result.ImageEndpoint。

// newOpenAIImagesOutputCounter 是 /v1/images 各出口用的计数器：过滤部分图时用合并前的判据。
func newOpenAIImagesOutputCounter() *openAIImageOutputCounter {
	counter := newOpenAIImageOutputCounter()
	counter.legacyPartialFilter = true
	return counter
}

// openAIImagesOutputsFromJSONBytes 数一份 /v1/images 的 JSON 响应。等同共享的
// countOpenAIResponseImageOutputsFromJSONBytes / collectOpenAIResponseImageOutputSizesFromJSONBytes（/v1/responses 与
// Grok 也在用，不能直接改），只是过滤部分图用合并前的判据。
func openAIImagesOutputsFromJSONBytes(body []byte) *openAIImageOutputCounter {
	counter := newOpenAIImagesOutputCounter()
	counter.AddJSONResponse(body)
	return counter
}

// skipsPartialImageOutputItem 是 addImageOutputItem 过滤部分图的那一行：带 legacyPartialFilter 时执行合并前
// 原样的判断，否则与上游相同。
func (c *openAIImageOutputCounter) skipsPartialImageOutputItem(item gjson.Result, itemType string) bool {
	if c.legacyPartialFilter {
		return strings.Contains(strings.ToLower(item.Raw), "partial_image")
	}
	return isPartialOpenAIImageOutputItem(item, itemType)
}
