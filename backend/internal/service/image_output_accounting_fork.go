package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// 二开：/v1/responses 非流式出图停在 status=generating 时照样计张。
//
// 上游 v0.2.33（3b3d5e74b）让共享计数器把 status=generating 的图片条目一律当部分图。成品条目可能停在
// generating、却已经带着 result，上游 f2ca16577 / 2b5944fd6 就是为它加的归一化
// （normalizeCompletedImageGenerationStatus，改成 completed）。各条链路数图的时机不同：
//
//   - Responses SSE 流式（含透传）、WS forwarder / ingress / http bridge：先归一化再计数，不受影响；
//   - /v1/responses 非流式的四个出口：直接数上游原文。客户拿到了图、账上却是 0 张，按文本 token 收费，
//     只有这里需要放行；
//   - WS passthrough、chat / messages 经 Responses 桥：数的也是没归一化的原始帧，但不放行，跟随上游。
//     合并前它们就是 0 张（chat / messages 的客户端本来就收不到图），放行会多出一笔合并前没有的按张收费。
//
// hook 四处：
//   - 上游回 JSON：openai_gateway_response_handling.go handleNonStreamingResponseWithOptions 与
//     openai_gateway_passthrough.go handleNonStreamingResponsePassthrough 取张数、尺寸的那两行。共享的 JSON 计数函数
//     Grok 生图也在用，不能直接改，所以改在出口；
//   - 上游回 SSE：image_output_accounting.go 的 countOpenAIImageOutputsFromSSEBody 与
//     collectOpenAIImageOutputSizesFromSSEBody 构造计数器的那一行。只有 handleSSEToJSONWithOptions 与
//     handlePassthroughSSEToJSON 两个出口在用这两个函数，所以改在函数里。
//
// isPartialOpenAIImageOutputItem 与上游逐字节一致。in_progress 不放行，跟随上游（上游用例钉着）。
// 这是修漏收，不是「生图保持合并前」那一类 hook，别跟着一起删；上游哪天让这四个出口也先归一化再计数，
// 才可以整个删掉。

// newOpenAIResponsesNonStreamOutputCounter 是 /v1/responses 非流式出口用的计数器：停在 generating、但已带着
// result 的图片条目算成品。
func newOpenAIResponsesNonStreamOutputCounter() *openAIImageOutputCounter {
	counter := newOpenAIImageOutputCounter()
	counter.generatingResultIsFinal = true
	return counter
}

// openAIResponsesNonStreamOutputsFromJSONBytes 数一份 /v1/responses 的非流式 JSON 响应。
func openAIResponsesNonStreamOutputsFromJSONBytes(body []byte) *openAIImageOutputCounter {
	counter := newOpenAIResponsesNonStreamOutputCounter()
	counter.AddJSONResponse(body)
	return counter
}

// skipsPartialImageOutputItem 是 addImageOutputItem 过滤部分图的那一行。计数器没有带二开标记时与上游相同；
// legacyPartialFilter 见 openai_images_output_count_fork.go。
func (c *openAIImageOutputCounter) skipsPartialImageOutputItem(item gjson.Result, itemType string) bool {
	if c.legacyPartialFilter {
		return strings.Contains(strings.ToLower(item.Raw), "partial_image")
	}
	if c.generatingResultIsFinal && isFinalGeneratingOpenAIImageItem(item) {
		return false
	}
	return isPartialOpenAIImageOutputItem(item, itemType)
}

// isFinalGeneratingOpenAIImageItem：status=generating、result 已经给全，且没有部分图字段。
func isFinalGeneratingOpenAIImageItem(item gjson.Result) bool {
	return strings.EqualFold(strings.TrimSpace(item.Get("status").String()), "generating") &&
		strings.TrimSpace(item.Get("result").String()) != "" &&
		!item.Get("partial_image_b64").Exists() && !item.Get("partial_image_index").Exists()
}
