package service

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"runtime"
	"strings"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// handleGeminiImagesNonStreamingResponse 是 ForwardGeminiImagesPassthrough 专属的非流式响应处理，
// 保持共享 handleOpenAIImagesNonStreamingResponse 100% 不动。
// 唯一增量是在 rewriteOpenAIImagesToStorageURL 删除 b64_json 之前先探测输出图真实像素尺寸
// （逐项优先读 b64_json 图像头，回落 data[i].size 或根字段 size）。
func (s *OpenAIGatewayService) handleGeminiImagesNonStreamingResponse(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	parsed *OpenAIImagesRequest,
) (OpenAIUsage, int, []string, error) {
	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return OpenAIUsage{}, 0, nil, err
	}
	body = s.backfillOpenAIImagesB64JSON(ctx, account, parsed, body)
	outputSizes := collectGeminiImagesPassthroughOutputSizes(body)
	body = s.rewriteOpenAIImagesToStorageURL(ctx, c, parsed, body)
	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := "application/json"
	if s.cfg != nil && !s.cfg.Security.ResponseHeaders.Enabled {
		if upstreamType := resp.Header.Get("Content-Type"); upstreamType != "" {
			contentType = upstreamType
		}
	}
	c.Data(resp.StatusCode, contentType, body)

	usagePtr, imageCount := extractGeminiImagesPassthroughUsageAndCount(body)
	var usage OpenAIUsage
	if usagePtr != nil {
		usage = *usagePtr
	}
	return usage, imageCount, outputSizes, nil
}

// isGeminiNative8KBillingAccount 判断 ForwardNative 是否启用 Gemini NB3 8K / 多图层像素面积计费口径。
// Antigravity 的 API Key 账号也会经由 gemini_v1beta_handler 走 ForwardNative，按 Platform 隔离以保持其既有行为不变。
func isGeminiNative8KBillingAccount(account *Account) bool {
	if account == nil {
		return true
	}
	platform := strings.TrimSpace(account.Platform)
	return platform == "" || platform == PlatformGemini
}

// hasNonEmptyRawJSONFieldValue 零分配判定 findJSONObjectFieldRaw 定位的字段值是否与
// strings.TrimSpace(item.Get(key).String()) != "" 等价（覆盖字符串、数字、布尔、复合 JSON 与 null）。
func hasNonEmptyRawJSONFieldValue(raw string, kind gjson.Type, found bool) bool {
	if !found {
		return false
	}
	switch kind {
	case gjson.String:
		return hasNonWhitespaceRawJSONString(raw, kind)
	case gjson.Null:
		return false
	case gjson.True, gjson.False, gjson.Number:
		return true
	case gjson.JSON:
		return strings.TrimSpace(raw) != ""
	default:
		return false
	}
}

// extractGeminiImagesPassthroughUsageAndCount 零拷贝提取 Gemini /v1/images/* 非流式响应的用量与出图张数，
// 语义与 extractOpenAIUsageFromJSONBytes 及 extractOpenAIImageCountFromJSONBytes 逐字段完全对齐，
// 但通过严格局部的 bodyView 避免 40-300 MB 响应体在 gjson.ParseBytes 与 \/ 反转义中产生整包拷贝，
// 且返回 OpenAIUsage 中的字符串字段（Quality）全部经 strings.Clone 脱离 body 底层数组。
func extractGeminiImagesPassthroughUsageAndCount(body []byte) (*OpenAIUsage, int) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil, 0
	}
	bodyView := unsafe.String(unsafe.SliceData(body), len(body))
	defer runtime.KeepAlive(body)

	root := gjson.Parse(bodyView)
	data := root.Get("data")
	responseObj := root.Get("response")

	var usage *OpenAIUsage
	if root.IsObject() {
		usageCandidates := []struct {
			parent         gjson.Result
			usagePath      string
			imageUsagePath string
		}{
			{parent: root, usagePath: "usage", imageUsagePath: "tool_usage.image_gen"},
			{parent: responseObj, usagePath: "usage", imageUsagePath: "tool_usage.image_gen"},
			{parent: data, usagePath: "usage", imageUsagePath: "tool_usage.image_gen"},
			{parent: data, usagePath: "response.usage", imageUsagePath: "response.tool_usage.image_gen"},
		}
		for _, candidate := range usageCandidates {
			if !candidate.parent.IsObject() {
				continue
			}
			if parsed, ok := openAIUsageFromGJSON(candidate.parent.Get(candidate.usagePath)); ok {
				mergeHostedImageGenToolUsage(candidate.parent.Get(candidate.imageUsagePath), &parsed)
				if strings.TrimSpace(parsed.Quality) == "" {
					parsed.Quality = extractOpenAIImageResponseQuality(root)
				}
				if parsed.Quality != "" {
					parsed.Quality = strings.Clone(parsed.Quality)
				}
				usage = &parsed
				break
			}
		}
	}

	imageCount := 0
	if data.IsArray() {
		data.ForEach(func(_, item gjson.Result) bool {
			if !item.IsObject() {
				return true
			}
			urlRaw, urlKind, urlFound := findJSONObjectFieldRaw(item.Raw, "url")
			if hasNonEmptyRawJSONFieldValue(urlRaw, urlKind, urlFound) {
				imageCount++
				return true
			}
			b64Raw, b64Kind, b64Found := findJSONObjectFieldRaw(item.Raw, "b64_json")
			if hasNonEmptyRawJSONFieldValue(b64Raw, b64Kind, b64Found) {
				imageCount++
			}
			return true
		})
		// 与 openAIImageOutputCounter.AddJSONResponse 对齐：若极端混合响应同时含 output / response.output 数组，取较大值。
		outputArr := root.Get("output")
		var respOutputArr gjson.Result
		if responseObj.IsObject() {
			respOutputArr = responseObj.Get("output")
		}
		if outputArr.IsArray() || respOutputArr.IsArray() {
			counter := newOpenAIImageOutputCounter()
			counter.addOutputArray(outputArr)
			counter.addOutputArray(respOutputArr)
			if outputCount := counter.Count(); outputCount > imageCount {
				imageCount = outputCount
			}
		}
	} else {
		imageCount = extractOpenAIImageCountFromJSONBytes(body)
	}

	return usage, imageCount
}

// collectGeminiImagesPassthroughOutputSizes 从 Gemini /v1/images/* 响应 JSON 探测每张图的尺寸：
// 使用严格局部的只读零拷贝 bodyView 与单次 gjson.Get(bodyView, "data") + ForEach 遍历，
// 逐项直接从 item.Raw 定位 b64_json 原始字面量并调用 detectImageDimensionsFromRawJSONBase64 探测像素，
// 避免 40-300 MB 整数组拷贝与含 \/ 转义时的整串 unescape；无合法图片头时回落 data[i].size 或根字段 size，
// 且返回切片中的全部字符串均脱离底层大 JSON 缓冲（含 !data.IsArray() 回落分支）。
func collectGeminiImagesPassthroughOutputSizes(body []byte) []string {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil
	}
	bodyView := unsafe.String(unsafe.SliceData(body), len(body))
	defer runtime.KeepAlive(body)

	data := gjson.Get(bodyView, "data")
	if !data.IsArray() {
		fallback := collectOpenAIResponseImageOutputSizesFromJSONBytes(body)
		if len(fallback) == 0 {
			return nil
		}
		cloned := make([]string, len(fallback))
		for i, s := range fallback {
			cloned[i] = strings.Clone(s)
		}
		return cloned
	}

	rootSizeLoaded := false
	rootSize := ""
	loadRootSize := func() string {
		if rootSizeLoaded {
			return rootSize
		}
		rootSizeLoaded = true
		for _, path := range []string{"size", "response.size", "tools.0.size", "response.tools.0.size"} {
			if value := strings.TrimSpace(gjson.Get(bodyView, path).String()); value != "" {
				if _, ok := ClassifyGeminiImageBillingTier(value); ok {
					// 脱离底层大 JSON body，避免 40-300 MB 响应字节滞留在 ForwardResult。
					rootSize = strings.Clone(value)
					break
				}
			}
		}
		return rootSize
	}

	var sizes []string
	data.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			return true
		}
		b64Raw, b64Kind, _ := findJSONObjectFieldRaw(item.Raw, "b64_json")
		hasB64 := hasNonWhitespaceRawJSONString(b64Raw, b64Kind)
		if !hasB64 {
			urlRaw, urlKind, _ := findJSONObjectFieldRaw(item.Raw, "url")
			if !hasNonWhitespaceRawJSONString(urlRaw, urlKind) {
				return true
			}
		}
		if hasB64 {
			if dim, ok := detectImageDimensionsFromRawJSONBase64(b64Raw); ok {
				sizes = append(sizes, dim)
				return true
			}
		}
		if sizeRaw, sizeKind, found := findJSONObjectFieldRaw(item.Raw, "size"); found && sizeKind == gjson.String && len(sizeRaw) >= 2 {
			itemSize := sizeRaw[1 : len(sizeRaw)-1]
			if strings.IndexByte(itemSize, '\\') >= 0 {
				itemSize = gjson.Parse(sizeRaw).String()
			}
			if itemSize = strings.TrimSpace(itemSize); itemSize != "" {
				if _, ok := ClassifyGeminiImageBillingTier(itemSize); ok {
					sizes = append(sizes, strings.Clone(itemSize))
					return true
				}
			}
		}
		if fallback := loadRootSize(); fallback != "" {
			sizes = append(sizes, fallback)
		}
		return true
	})

	if len(sizes) == 0 {
		return nil
	}
	return sizes
}

// geminiSSEMediaFingerprint 为 collectGeminiSSEObserved 跨 chunk 媒体去重提供固定大小的轻量键。
// 包含 thought 布尔位，确保客户端 HTTP 响应中 thought: true 草稿图与正式图互不覆盖。
type geminiSSEMediaFingerprint struct {
	thought  bool
	kind     geminiImagePartSource
	mimeType string
	dataLen  int
	digest   [sha256.Size]byte
}

type geminiSSEMediaCollector struct {
	order               []geminiSSEMediaFingerprint
	partsByFP           map[geminiSSEMediaFingerprint][]map[string]any
	chunksWithMedia     int
	lastWithPartsCounts map[geminiSSEMediaFingerprint]int
	normalTextParts     []string
	thoughtTextParts    []string
}

func isGeminiMediaPartMap(part map[string]any) bool {
	if len(part) == 0 {
		return false
	}
	for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
		if obj, ok := part[key].(map[string]any); ok && obj != nil {
			return true
		}
	}
	return false
}

func hashGeminiMediaContentSample(content string) [sha256.Size]byte {
	h := sha256.New()
	if len(content) <= geminiImageFingerprintSampleBytes*3 {
		_, _ = io.WriteString(h, content)
	} else {
		midStart := (len(content) - geminiImageFingerprintSampleBytes) / 2
		_, _ = io.WriteString(h, content[:geminiImageFingerprintSampleBytes])
		_, _ = io.WriteString(h, content[midStart:midStart+geminiImageFingerprintSampleBytes])
		_, _ = io.WriteString(h, content[len(content)-geminiImageFingerprintSampleBytes:])
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}

func extractGeminiMediaPartInfo(part map[string]any) (geminiSSEMediaFingerprint, bool) {
	if len(part) == 0 {
		return geminiSSEMediaFingerprint{}, false
	}
	thought := isGeminiThoughtPart(part)
	for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
		mediaObj, ok := part[key].(map[string]any)
		if !ok || mediaObj == nil {
			continue
		}
		mimeStr, _ := mediaObj["mimeType"].(string)
		if mimeStr == "" {
			mimeStr, _ = mediaObj["mime_type"].(string)
		}
		normalizedMIME := normalizeGeminiMediaMIMEType(mimeStr)

		kind := geminiImagePartInline
		var content string
		if key == "fileData" || key == "file_data" {
			kind = geminiImagePartFile
			content, _ = mediaObj["fileUri"].(string)
			if content == "" {
				content, _ = mediaObj["file_uri"].(string)
			}
			content = strings.TrimSpace(content)
		} else {
			content, _ = mediaObj["data"].(string)
		}
		return geminiSSEMediaFingerprint{
			thought:  thought,
			kind:     kind,
			mimeType: normalizedMIME,
			dataLen:  len(content),
			digest:   hashGeminiMediaContentSample(content),
		}, true
	}
	return geminiSSEMediaFingerprint{}, false
}

func (c *geminiSSEMediaCollector) observeParts(parts []map[string]any) {
	if c == nil || len(parts) == 0 {
		return
	}

	var chunkMedia map[geminiSSEMediaFingerprint][]map[string]any
	var chunkOrder []geminiSSEMediaFingerprint

	for _, part := range parts {
		if fp, ok := extractGeminiMediaPartInfo(part); ok {
			if chunkMedia == nil {
				chunkMedia = make(map[geminiSSEMediaFingerprint][]map[string]any)
			}
			if _, exists := chunkMedia[fp]; !exists {
				chunkOrder = append(chunkOrder, fp)
			}
			chunkMedia[fp] = append(chunkMedia[fp], part)
			continue
		}
		if text, ok := part["text"].(string); ok && text != "" {
			if isGeminiThoughtPart(part) {
				c.thoughtTextParts = append(c.thoughtTextParts, text)
			} else {
				c.normalTextParts = append(c.normalTextParts, text)
			}
		}
	}

	if len(chunkMedia) == 0 {
		c.lastWithPartsCounts = nil
		return
	}

	c.chunksWithMedia++
	if c.partsByFP == nil {
		c.partsByFP = make(map[geminiSSEMediaFingerprint][]map[string]any, len(chunkMedia))
	}
	c.lastWithPartsCounts = make(map[geminiSSEMediaFingerprint]int, len(chunkMedia))
	for _, fp := range chunkOrder {
		chunkList := chunkMedia[fp]
		c.lastWithPartsCounts[fp] = len(chunkList)
		existing := c.partsByFP[fp]
		if existing == nil {
			c.order = append(c.order, fp)
		}
		if len(chunkList) > len(existing) {
			copied := make([]map[string]any, len(chunkList))
			copy(copied, chunkList)
			c.partsByFP[fp] = copied
		}
	}
}

// needsMerge 仅当媒体 part 实际跨越多个不同 chunk，或早期 chunk 出现过而 lastWithParts 缺失时返回 true。
// 纯文本流与单 chunk SSE（如 gemini-go）恒返回 false，保持既有快路径逐字节不变。
func (c *geminiSSEMediaCollector) needsMerge() bool {
	if c == nil || len(c.partsByFP) == 0 {
		return false
	}
	if c.chunksWithMedia > 1 {
		return true
	}
	for fp, parts := range c.partsByFP {
		if c.lastWithPartsCounts[fp] < len(parts) {
			return true
		}
	}
	return false
}

func (c *geminiSSEMediaCollector) allParts() []map[string]any {
	if c == nil || len(c.order) == 0 {
		return nil
	}
	total := 0
	for _, fp := range c.order {
		total += len(c.partsByFP[fp])
	}
	out := make([]map[string]any, 0, total)
	for _, fp := range c.order {
		out = append(out, c.partsByFP[fp]...)
	}
	return out
}

func cloneShallowMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func firstGeminiCandidateMap(resp map[string]any) map[string]any {
	if len(resp) == 0 {
		return nil
	}
	candidates, ok := resp["candidates"].([]any)
	if !ok || len(candidates) == 0 {
		return nil
	}
	cand, _ := candidates[0].(map[string]any)
	return cand
}

func hasNonEmptyStringField(m map[string]any, key string) bool {
	if len(m) == 0 {
		return false
	}
	v, ok := m[key].(string)
	return ok && strings.TrimSpace(v) != ""
}

func hasNonEmptySliceField(m map[string]any, key string) bool {
	if len(m) == 0 {
		return false
	}
	v, ok := m[key].([]any)
	return ok && len(v) > 0
}

func hasNonEmptyMapField(m map[string]any, key string) bool {
	if len(m) == 0 {
		return false
	}
	v, ok := m[key].(map[string]any)
	return ok && len(v) > 0
}

// mergeCollectedGeminiMediaParts 仅在跨 chunk 媒体合并路径触发：
// 从零重建 candidates[0].content.parts（根绝重复叠加）、隔离 thought: true 文本与正文、
// 原样保留 thought: true 媒体 part 给客户端，从 last 补齐缺失的 finishReason/safetyRatings/modelVersion，
// 并始终采用 last 中最新的非空 usageMetadata。
func mergeCollectedGeminiMediaParts(base, last map[string]any, collector *geminiSSEMediaCollector) map[string]any {
	result := cloneShallowMap(base)

	var candidates []any
	if existingCands, ok := result["candidates"].([]any); ok && len(existingCands) > 0 {
		candidates = make([]any, len(existingCands))
		copy(candidates, existingCands)
	} else {
		candidates = []any{map[string]any{}}
	}

	var candidate map[string]any
	if existingCand, ok := candidates[0].(map[string]any); ok && existingCand != nil {
		candidate = cloneShallowMap(existingCand)
	} else {
		candidate = make(map[string]any)
	}

	var content map[string]any
	if existingContent, ok := candidate["content"].(map[string]any); ok && existingContent != nil {
		content = cloneShallowMap(existingContent)
	} else {
		content = map[string]any{"role": "model"}
	}

	existingParts, _ := content["parts"].([]any)
	mediaParts := collector.allParts()
	mergedThoughtText := strings.Join(collector.thoughtTextParts, "")
	mergedNormalText := strings.Join(collector.normalTextParts, "")

	newParts := make([]any, 0, len(existingParts)+len(mediaParts)+2)
	thoughtTextEmitted := false
	normalTextEmitted := false

	for _, p := range existingParts {
		pm, ok := p.(map[string]any)
		if !ok {
			newParts = append(newParts, p)
			continue
		}
		if isGeminiMediaPartMap(pm) {
			// 所有媒体 part 统一从 collector.allParts() 写入，避免与 base 中原有项重复叠加。
			continue
		}
		if _, hasText := pm["text"]; hasText {
			if isGeminiThoughtPart(pm) {
				if !thoughtTextEmitted {
					newPart := cloneShallowMap(pm)
					if mergedThoughtText != "" {
						newPart["text"] = mergedThoughtText
					}
					newParts = append(newParts, newPart)
					thoughtTextEmitted = true
				} else if textStr, _ := pm["text"].(string); textStr == "" {
					newParts = append(newParts, pm)
				}
				continue
			}
			if !normalTextEmitted {
				newPart := cloneShallowMap(pm)
				if mergedNormalText != "" {
					newPart["text"] = mergedNormalText
				}
				newParts = append(newParts, newPart)
				normalTextEmitted = true
			} else if textStr, _ := pm["text"].(string); textStr == "" {
				newParts = append(newParts, pm)
			}
			continue
		}
		// 保留其他非媒体、非文本 part（如 functionCall / executableCode 等）。
		newParts = append(newParts, pm)
	}

	if mergedThoughtText != "" && !thoughtTextEmitted {
		newParts = append([]any{map[string]any{"text": mergedThoughtText, "thought": true}}, newParts...)
	}
	if mergedNormalText != "" && !normalTextEmitted {
		newParts = append(newParts, map[string]any{"text": mergedNormalText})
	}
	for _, mp := range mediaParts {
		newParts = append(newParts, mp)
	}

	content["parts"] = newParts
	candidate["content"] = content

	if last != nil {
		baseMissingFinish := !hasNonEmptyStringField(candidate, "finishReason")
		if lastCand := firstGeminiCandidateMap(last); lastCand != nil {
			if baseMissingFinish && hasNonEmptyStringField(lastCand, "finishReason") {
				candidate["finishReason"] = lastCand["finishReason"]
			}
			if !hasNonEmptySliceField(candidate, "safetyRatings") && hasNonEmptySliceField(lastCand, "safetyRatings") {
				candidate["safetyRatings"] = lastCand["safetyRatings"]
			}
		}
		if hasNonEmptyMapField(last, "usageMetadata") {
			result["usageMetadata"] = last["usageMetadata"]
		}
		if !hasNonEmptyStringField(result, "modelVersion") && hasNonEmptyStringField(last, "modelVersion") {
			result["modelVersion"] = last["modelVersion"]
		}
	}

	candidates[0] = candidate
	result["candidates"] = candidates
	return result
}
