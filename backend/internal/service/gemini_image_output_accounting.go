package service

import (
	"github.com/gin-gonic/gin"
)

// geminiImageOutputCounterKey 是请求级图片计数器挂在 gin.Context 上的键。
const geminiImageOutputCounterKey = "gemini_image_output_counter"

// geminiImageOutputCounter 记录一次转发里 Gemini 上游真正回吐的图片数量与探测到的栅格尺寸。
//
// 采用基于轻量内容指纹的 multiset-max 计数，同时正确处理：
//   - 非流式与单 chunk SSE（如 gemini-go 多图层）；
//   - 累积式 SSE（重复整段重发不重复计费，同 chunk 内两张同内容图精确计 2）；
//   - 增量式 SSE（多图分散在不同 chunk 时逐图累计）；
//   - 思考草稿图跳过（thought: true 仅在计费层跳过，不改客户端响应）；
//   - SVG_LAYERING 栅格优先口径（rasterTotal > 0 ? rasterTotal : svgTotal）。
type geminiImageOutputCounter struct {
	rasterCounts map[geminiImageFingerprint]int
	svgCounts    map[geminiImageFingerprint]int
	rasterDims   map[geminiImageFingerprint]string
	rasterOrder  []geminiImageFingerprint
	// count 是上游 Interactions 链路自行统计后写入的张数（recordObservedGeminiImageCount）。
	count int
}

// beginGeminiImageOutputObservation 在每次 Forward 开头重置计数器。
// failover 会拿同一个 gin.Context 重跑转发，不重置就会把上一个账号的图数带进来。
func beginGeminiImageOutputObservation(c *gin.Context) *geminiImageOutputCounter {
	if c == nil {
		return nil
	}
	counter := &geminiImageOutputCounter{}
	c.Set(geminiImageOutputCounterKey, counter)
	return counter
}

func geminiImageOutputCounterFromContext(c *gin.Context) *geminiImageOutputCounter {
	if c == nil {
		return nil
	}
	value, ok := c.Get(geminiImageOutputCounterKey)
	if !ok {
		return nil
	}
	counter, _ := value.(*geminiImageOutputCounter)
	return counter
}

// observeGeminiImageOutputs 观测一段上游响应（整份或单个 chunk）里的图片。
// 调用点与 upstreamResponseModelObserver.ObserveGemini 一一对应——那里拿得到
// 解包后的上游响应体，这里需要的是同一份字节。
func observeGeminiImageOutputs(c *gin.Context, payload []byte) {
	counter := geminiImageOutputCounterFromContext(c)
	if counter == nil {
		return
	}
	counter.observePayload(payload, true)
}

func observedGeminiImageOutputs(c *gin.Context) int {
	counter := geminiImageOutputCounterFromContext(c)
	if counter == nil {
		return 0
	}
	return counter.totalCount()
}

func observedGeminiImageOutputSizes(c *gin.Context) []string {
	counter := geminiImageOutputCounterFromContext(c)
	if counter == nil {
		return nil
	}
	return counter.outputSizes()
}

// resolveGeminiImageCount 决定本次请求按几张图计费。
//
// 优先用上游真正返回的图片数：走 GeminiMessagesCompatService 的账号多是
// API Key + 自定义模型映射，客户端请求名和上游模型名都可能是站长自取的别名
// （issue #5358 里的 nana-banana-2），isImageGenerationModel 的白名单必然判不出，
// 于是 ImageCount=0，calculateRecordUsageCost 整条按次计费分支不触发，
// 生图请求全部记 $0。
//
// 只有响应里数不出图时（例如聚合函数丢掉了图片 part）才退回既有的模型名
// 启发式，保证老行为不回退；这里额外也认映射后的上游模型名，与 shouldSkipCodexPlanGatedImageModelCooldown 对
// requestedModel / modelKey 双取的口径一致。
func resolveGeminiImageCount(c *gin.Context, originalModel, mappedModel string) int {
	if observed := observedGeminiImageOutputs(c); observed > 0 {
		return observed
	}
	if isImageGenerationModel(originalModel) || isImageGenerationModel(mappedModel) {
		return 1
	}
	return 0
}

// countGeminiImageOutputs 统计一段 Gemini 响应 JSON 里的可计费图片产出数，跳过 thought=true 的思考中间帧。
// 二开：复用请求级观测口径（指纹去重 + 栅格优先、纯 SVG 才按 SVG 计），上游 Interactions 链路兜底也走这里。
func countGeminiImageOutputs(payload []byte) int {
	var counter geminiImageOutputCounter
	counter.observePayload(payload, false)
	return counter.totalCount()
}

// geminiImagePartKind 及下面的 MIME 分类与上游一致，供 Interactions 链路（gemini_interactions_service.go）使用。
type geminiImagePartKind uint8

const (
	geminiImagePartNone geminiImagePartKind = iota
	geminiImagePartRaster
	geminiImagePartSVG
)

func geminiImageKindForMIME(mimeType string) geminiImagePartKind {
	if isGeminiInlineImageMIMEType(mimeType) {
		return geminiImagePartRaster
	}
	if mimeType == "image/svg+xml" {
		return geminiImagePartSVG
	}
	return geminiImagePartNone
}
