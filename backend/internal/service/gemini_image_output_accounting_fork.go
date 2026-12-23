package service

import (
	"crypto/sha256"
	"io"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	geminiImageFingerprintSampleBytes     = 512
	geminiImageHeaderFastProbeBase64Chars = 16 * 1024
	maxGeminiImageHeaderBase64Chars       = ((int(maxOpenAIImageDimensionProbeBytes) + 2) / 3) * 4
	geminiImageFileURIMaxUnescapeBytes    = 4096
)

type geminiImagePartSource uint8

const (
	geminiImagePartInline geminiImagePartSource = 1
	geminiImagePartFile   geminiImagePartSource = 2
)

// geminiImageFingerprint 以固定大小结构体作为图片多重集去重键：
// 对大 inlineData 仅采样头/中/尾各 512B 的 SHA-256 + (kind, mimeType, rawLen)，避免 40-80 MB 整串拷贝。
type geminiImageFingerprint struct {
	kind     geminiImagePartSource
	mimeType string
	rawLen   int
	digest   [sha256.Size]byte
}

type geminiObservedPartImage struct {
	fp       geminiImageFingerprint
	kind     geminiImagePartSource
	isRaster bool
	rawData  string
}

func normalizeGeminiMediaMIMEType(mimeType string) string {
	trimmed := strings.TrimSpace(mimeType)
	if semi := strings.IndexByte(trimmed, ';'); semi >= 0 {
		trimmed = strings.TrimSpace(trimmed[:semi])
	}
	lower := strings.ToLower(trimmed)
	// 脱离底层大 JSON 响应串引用：对已知图片 MIME 归并到静态常量（零堆分配），
	// 其余值走 strings.Clone，避免 40–300 MB candidates.Raw 通过 fp.mimeType 滞留在 gin.Context。
	switch lower {
	case "":
		return ""
	case "image/gif":
		return "image/gif"
	case "image/jpeg":
		return "image/jpeg"
	case "image/png":
		return "image/png"
	case "image/webp":
		return "image/webp"
	case "image/svg+xml":
		return "image/svg+xml"
	default:
		return strings.Clone(lower)
	}
}

func isGeminiSVGImageMIMEType(mimeType string) bool {
	return normalizeGeminiMediaMIMEType(mimeType) == "image/svg+xml"
}

func stripJSONQuotes(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1]
	}
	return raw
}

func parseHex4(s string) (rune, bool) {
	if len(s) != 4 {
		return 0, false
	}
	var val rune
	for i := 0; i < 4; i++ {
		c := s[i]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return 0, false
		}
		val = (val << 4) | d
	}
	return val, true
}

// hasNonWhitespaceRawJSONString 零分配判定原始 JSON 字符串字面量（含引号）是否包含非空白内容。
func hasNonWhitespaceRawJSONString(raw string, kind gjson.Type) bool {
	if kind != gjson.String {
		return false
	}
	content := stripJSONQuotes(raw)
	for i := 0; i < len(content); i++ {
		switch content[i] {
		case ' ', '\t', '\n', '\r', '\f':
			continue
		case '\\':
			if i+1 >= len(content) {
				return false
			}
			switch content[i+1] {
			case 't', 'n', 'r', 'f':
				i++
				continue
			case 'u':
				if i+5 < len(content) {
					if r, ok := parseHex4(content[i+2 : i+6]); ok && unicode.IsSpace(r) {
						i += 5
						continue
					}
				}
				return true
			default:
				return true
			}
		default:
			if content[i] >= 0x80 {
				r, size := utf8.DecodeRuneInString(content[i:])
				if unicode.IsSpace(r) {
					i += size - 1
					continue
				}
			}
			return true
		}
	}
	return false
}

func buildGeminiImageFingerprint(kind geminiImagePartSource, normalizedMIME string, rawJSONString string) geminiImageFingerprint {
	rawContent := stripJSONQuotes(rawJSONString)
	h := sha256.New()
	rawLen := len(rawContent)

	if kind == geminiImagePartFile {
		uri := rawContent
		if len(rawContent) <= geminiImageFileURIMaxUnescapeBytes {
			if strings.IndexByte(rawContent, '\\') >= 0 {
				uri = gjson.Parse(rawJSONString).String()
			}
			uri = strings.TrimSpace(uri)
		}
		rawLen = len(uri)
		_, _ = io.WriteString(h, uri)
	} else if len(rawContent) <= geminiImageFingerprintSampleBytes*3 {
		_, _ = io.WriteString(h, rawContent)
	} else {
		midStart := (len(rawContent) - geminiImageFingerprintSampleBytes) / 2
		_, _ = io.WriteString(h, rawContent[:geminiImageFingerprintSampleBytes])
		_, _ = io.WriteString(h, rawContent[midStart:midStart+geminiImageFingerprintSampleBytes])
		_, _ = io.WriteString(h, rawContent[len(rawContent)-geminiImageFingerprintSampleBytes:])
	}

	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return geminiImageFingerprint{
		kind:     kind,
		mimeType: normalizedMIME,
		rawLen:   rawLen,
		digest:   digest,
	}
}

func stripOptionalDataURIPrefix(rawContent string) (string, bool) {
	i := 0
	for i < len(rawContent) {
		switch rawContent[i] {
		case ' ', '\t', '\n', '\r', '\f':
			i++
		case '\\':
			if i+1 < len(rawContent) && (rawContent[i+1] == 'n' || rawContent[i+1] == 'r' || rawContent[i+1] == 't' || rawContent[i+1] == 'f') {
				i += 2
				continue
			}
			goto doneLeading
		default:
			goto doneLeading
		}
	}
doneLeading:
	rawContent = rawContent[i:]
	if len(rawContent) < 5 || !strings.EqualFold(rawContent[:5], "data:") {
		return rawContent, true
	}
	limit := min(len(rawContent), 256)
	comma := strings.IndexByte(rawContent[:limit], ',')
	if comma < 0 || comma+1 >= len(rawContent) {
		return "", false
	}
	return rawContent[comma+1:], true
}

func extractBase64PrefixFromRawJSON(rawContent string, maxChars int) (prefix string, truncated bool, ok bool) {
	if rawContent == "" || maxChars <= 0 {
		return "", false, false
	}

	// Fast path: 无反斜杠与空白时直接零拷贝切分前缀。
	fastLimit := min(len(rawContent), maxChars)
	firstSpecial := -1
	for i := 0; i < fastLimit; i++ {
		switch rawContent[i] {
		case '\\', ' ', '\t', '\n', '\r', '\f':
			firstSpecial = i
		}
		if firstSpecial >= 0 {
			break
		}
	}
	if firstSpecial < 0 {
		if len(rawContent) > maxChars {
			aligned := maxChars &^ 3
			return rawContent[:aligned], true, aligned > 0
		}
		return rawContent, false, true
	}

	// Slow path: 仅对受限前缀窗口做轻量 JSON 反转义（含 \/、\n、\r、\t、\uXXXX）与空白剥离。
	maxRawScan := min(len(rawContent), maxChars*2+64)
	buf := make([]byte, 0, fastLimit)
	buf = append(buf, rawContent[:firstSpecial]...)

	i := firstSpecial
	for i < maxRawScan && len(buf) < maxChars {
		b := rawContent[i]
		switch b {
		case ' ', '\t', '\n', '\r', '\f':
			i++
		case '\\':
			if i+1 >= len(rawContent) {
				return "", false, false
			}
			switch rawContent[i+1] {
			case '/', '\\', '"':
				buf = append(buf, rawContent[i+1])
				i += 2
			case 'n', 'r', 't', 'f':
				i += 2
			case 'b':
				buf = append(buf, '\b')
				i += 2
			case 'u':
				if i+5 >= len(rawContent) {
					return "", false, false
				}
				r, valid := parseHex4(rawContent[i+2 : i+6])
				if !valid {
					return "", false, false
				}
				if !unicode.IsSpace(r) {
					if r < 0x80 {
						buf = append(buf, byte(r))
					} else {
						buf = utf8.AppendRune(buf, r)
					}
				}
				i += 6
			default:
				return "", false, false
			}
		default:
			buf = append(buf, b)
			i++
		}
	}

	truncated = i < len(rawContent)
	if truncated {
		buf = buf[:len(buf)&^3]
	}
	if len(buf) == 0 {
		return "", truncated, false
	}
	return string(buf), truncated, true
}

// detectImageDimensionsFromRawJSONBase64 直接从 gjson 原始 JSON 字符串探测图像像素尺寸（"WxH"），
// 仅扫描/反转义不超过 1 MiB 解码上限的前缀，避免复制 40-80 MB 完整 base64 串。
func detectImageDimensionsFromRawJSONBase64(rawJSONString string) (string, bool) {
	content := stripJSONQuotes(rawJSONString)
	if content == "" {
		return "", false
	}
	content, ok := stripOptionalDataURIPrefix(content)
	if !ok || content == "" {
		return "", false
	}

	// Stage 1: 先用 16 KiB 前缀快速探测（覆盖 PNG/WebP/GIF 与绝大多数 JPEG），
	// 仅当被截断且未能解出头时再扩至完整 1 MiB 探测窗口（如超大 EXIF JPEG）。
	prefix, truncated, ok := extractBase64PrefixFromRawJSON(content, geminiImageHeaderFastProbeBase64Chars)
	if ok {
		if dim := detectOpenAIImageResultSize(prefix); dim != "" {
			return dim, true
		}
	}
	if !truncated {
		return "", false
	}

	prefix, _, ok = extractBase64PrefixFromRawJSON(content, maxGeminiImageHeaderBase64Chars)
	if !ok {
		return "", false
	}
	if dim := detectOpenAIImageResultSize(prefix); dim != "" {
		return dim, true
	}
	return "", false
}

func extractGeminiPartImage(part gjson.Result) (geminiObservedPartImage, bool) {
	for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
		imageRaw, imageKind, imageFound := findJSONObjectFieldRaw(part.Raw, key)
		if !imageFound || imageKind != gjson.JSON || len(imageRaw) == 0 || imageRaw[0] != '{' {
			continue
		}
		mimeRaw, mimeKind, mimeFound := findJSONObjectFieldRaw(imageRaw, "mimeType")
		if !mimeFound || mimeKind == gjson.Null {
			mimeRaw, mimeKind, mimeFound = findJSONObjectFieldRaw(imageRaw, "mime_type")
		}
		if !mimeFound || mimeKind != gjson.String {
			continue
		}
		mimeStr := stripJSONQuotes(mimeRaw)
		if strings.IndexByte(mimeStr, '\\') >= 0 {
			mimeStr = gjson.Parse(mimeRaw).String()
		}
		normalizedMIME := normalizeGeminiMediaMIMEType(mimeStr)
		isRaster := isGeminiInlineImageMIMEType(normalizedMIME)
		isSVG := !isRaster && isGeminiSVGImageMIMEType(normalizedMIME)
		if !isRaster && !isSVG {
			continue
		}

		kind := geminiImagePartInline
		var (
			dataRaw   string
			dataKind  gjson.Type
			dataFound bool
		)
		if key == "fileData" || key == "file_data" {
			kind = geminiImagePartFile
			dataRaw, dataKind, dataFound = findJSONObjectFieldRaw(imageRaw, "fileUri")
			if !dataFound || dataKind == gjson.Null {
				dataRaw, dataKind, dataFound = findJSONObjectFieldRaw(imageRaw, "file_uri")
			}
		} else {
			// 直接定位原始 JSON 字面量，避免含 \/ 或 \uXXXX 的 40-80 MB base64 触发 gjson.unescape 整串拷贝。
			dataRaw, dataKind, dataFound = findJSONObjectFieldRaw(imageRaw, "data")
		}
		// 只认带有实际数据或 URI 的图片 part；同一个 part 最多计费一次。
		if !dataFound || !hasNonWhitespaceRawJSONString(dataRaw, dataKind) {
			continue
		}
		return geminiObservedPartImage{
			fp:       buildGeminiImageFingerprint(kind, normalizedMIME, dataRaw),
			kind:     kind,
			isRaster: isRaster,
			rawData:  dataRaw,
		}, true
	}
	return geminiObservedPartImage{}, false
}

func (c *geminiImageOutputCounter) observePayload(payload []byte, probeDimensions bool) {
	if c == nil || len(payload) == 0 || !gjson.ValidBytes(payload) {
		return
	}
	// 严格局部的只读零拷贝视图：counter 中保存的 mimeType 已由 normalizeGeminiMediaMIMEType 脱离，
	// digest 为定长值数组，dim 由 detectImageDimensionsFromRawJSONBase64 经 fmt.Sprintf 新分配，绝不滞留 payload。
	payloadView := unsafe.String(unsafe.SliceData(payload), len(payload))
	defer runtime.KeepAlive(payload)

	var (
		chunkRaster      map[geminiImageFingerprint]int
		chunkSVG         map[geminiImageFingerprint]int
		chunkRasterRaw   map[geminiImageFingerprint]string
		chunkRasterOrder []geminiImageFingerprint
	)

	gjson.Get(payloadView, "candidates").ForEach(func(_, candidate gjson.Result) bool {
		candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
			// 思考草稿图仅在计费层跳过（不参与栅格/SVG 统计与像素探测，不影响返回给客户端的响应体）。
			if part.Get("thought").Bool() {
				return true
			}
			observed, ok := extractGeminiPartImage(part)
			if !ok {
				return true
			}
			if observed.isRaster {
				if chunkRaster == nil {
					chunkRaster = make(map[geminiImageFingerprint]int)
				}
				chunkRaster[observed.fp]++
				if chunkRaster[observed.fp] == 1 {
					if _, seen := c.rasterCounts[observed.fp]; !seen {
						chunkRasterOrder = append(chunkRasterOrder, observed.fp)
						if probeDimensions && observed.kind == geminiImagePartInline {
							if chunkRasterRaw == nil {
								chunkRasterRaw = make(map[geminiImageFingerprint]string)
							}
							chunkRasterRaw[observed.fp] = observed.rawData
						}
					}
				}
			} else {
				if chunkSVG == nil {
					chunkSVG = make(map[geminiImageFingerprint]int)
				}
				chunkSVG[observed.fp]++
			}
			return true
		})
		return true
	})

	if len(chunkRaster) > 0 {
		if c.rasterCounts == nil {
			c.rasterCounts = make(map[geminiImageFingerprint]int, len(chunkRaster))
		}
		for _, fp := range chunkRasterOrder {
			c.rasterOrder = append(c.rasterOrder, fp)
			if rawData, ok := chunkRasterRaw[fp]; ok {
				if dim, ok := detectImageDimensionsFromRawJSONBase64(rawData); ok {
					if c.rasterDims == nil {
						c.rasterDims = make(map[geminiImageFingerprint]string)
					}
					c.rasterDims[fp] = dim
				}
			}
		}
		for fp, n := range chunkRaster {
			if n > c.rasterCounts[fp] {
				c.rasterCounts[fp] = n
			}
		}
	}

	if len(chunkSVG) > 0 {
		if c.svgCounts == nil {
			c.svgCounts = make(map[geminiImageFingerprint]int, len(chunkSVG))
		}
		for fp, n := range chunkSVG {
			if n > c.svgCounts[fp] {
				c.svgCounts[fp] = n
			}
		}
	}
}

func (c *geminiImageOutputCounter) totalCount() int {
	if c == nil {
		return 0
	}
	rasterTotal := 0
	for _, n := range c.rasterCounts {
		rasterTotal += n
	}
	if rasterTotal > 0 {
		return max(rasterTotal, c.count)
	}
	svgTotal := 0
	for _, n := range c.svgCounts {
		svgTotal += n
	}
	return max(svgTotal, c.count)
}

func (c *geminiImageOutputCounter) outputSizes() []string {
	if c == nil || len(c.rasterOrder) == 0 || len(c.rasterDims) == 0 {
		return nil
	}
	var sizes []string
	for _, fp := range c.rasterOrder {
		count := c.rasterCounts[fp]
		if count <= 0 {
			continue
		}
		dim := c.rasterDims[fp]
		if dim == "" {
			continue
		}
		for range count {
			sizes = append(sizes, dim)
		}
	}
	return sizes
}

// isGeminiImageCountFallbackModel 等价于 v0.2.30 的 isImageGenerationModel：「名字像生图模型就兜底按 1 张
// 计费」只对这些模型生效。
//
// 上游 v0.2.31（cc46dee39）把 gemini-nano-banana-3 加进了 isImageGenerationModel，兜底随之对它生效：
// 安全拦截、纯文本回复这类 200 但没有图的响应会被收一张图的钱。二开对 NB3 只按实际出图数计费
// （设计文档 2026-12-11 §2.3：有图按图算，0 图不按图扣费）。
func isGeminiImageCountFallbackModel(model string) bool {
	return isImageGenerationModel(model) && !isGeminiNanoBanana3Model(model)
}

// resolveGeminiGenerateContentImageCount 是 /v1beta generateContent 与 /v1/messages 的张数口径，与
// resolveGeminiImageCount 只差上面的兜底名单。上游新增的 Interactions 链路直接用 resolveGeminiImageCount。
func resolveGeminiGenerateContentImageCount(c *gin.Context, originalModel, mappedModel string) int {
	if observed := observedGeminiImageOutputs(c); observed > 0 {
		return observed
	}
	if isGeminiImageCountFallbackModel(originalModel) || isGeminiImageCountFallbackModel(mappedModel) {
		return 1
	}
	return 0
}
