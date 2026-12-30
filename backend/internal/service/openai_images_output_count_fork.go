package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// 二开：OpenAI 分组 /v1/images 流式出口的计张、以及「一张图都没数到」时的计费保持合并前。
//
// 上游 v0.2.33 改了两处共享的计张 / 计费：
//
//   - 3b3d5e74b：openAIImageOutputCounter 过滤部分图的判据。合并前是「图片条目原文里出现 partial_image 就跳过」，
//     合并后看 type / status / partial_image_b64 这些字段。差别出在完成事件上：带 status=generating /
//     in_progress 的从计 1 张变成不计；原文里出现 partial_image 字样（回显 partial_images 参数、改写后的提示词里
//     提到）的从不计变成计 1 张。直调流式出口还靠张数判断有没有出图，数到 0 张会在图后面补一帧 error 且不计费。
//     官方完成事件不带这些字段，中转可能带。
//   - 918cbacda / 3b3d5e74b：零图免单。价卡按图片计费、一张图都没数到时，从收 1 张变成 0 元。生图里只有
//     API Key 流式出口会带着 0 张的结果去计费：只回错误事件、空流、部分图之后断流、没有 type 的扁平行。
//
// 按「生图链路既有行为逐字节保持」（包括计费），/v1/images 保持合并前口径，其余链路跟随上游。
//
// hook 三处：
//   - openai_images.go handleOpenAIImagesStreamingResponse（API Key 流式与直调流式共用）构造计数器的那一行；
//   - image_output_accounting.go addImageOutputItem 过滤部分图的那一行（配合计数器上的 legacyPartialFilter 字段）；
//   - openai_gateway_usage.go calculateOpenAIRecordUsageTokenCostForResult 取 imageCountUnmeasured 的那一行：
//     /v1/images 的结果（ImageEndpoint）当作「张数未知」，上游对这种结果本来就照旧收 1 张。
//
// 想让生图跟随上游：第一处换回 newOpenAIImageOutputCounter()，第二处换回
// isPartialOpenAIImageOutputItem(item, itemType)，第三处删掉 || result.ImageEndpoint。

// newOpenAIImagesStreamOutputCounter 是 /v1/images 流式出口用的计数器：过滤部分图时用合并前的判据。
func newOpenAIImagesStreamOutputCounter() *openAIImageOutputCounter {
	counter := newOpenAIImageOutputCounter()
	counter.legacyPartialFilter = true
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
