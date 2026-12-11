package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 生图返回对象存储 URL（分组开关 Group.ImageReturnURL，仅 openai / gemini 平台）。
//
// 语义（刻意选的「客户端优先」，保证老客户端零变化）：
//   - 开关关闭          -> 行为完全不变。
//   - 开关开启 + 客户端未显式要求 url -> 行为完全不变（gpt-image-* 默认仍返回 b64_json）。
//   - 开关开启 + 客户端显式 response_format=url -> 图片转存对象存储，
//     响应里 data[i].url 换成对象存储短链接（预签名，过期时间见后台设置，默认 24h），
//     同时删除 data[i].b64_json。
//
// 开关只是「准入」，不改写 parsed.ResponseFormat —— 那个字段还参与账号能力分级
// （见 resolveOpenAIImagesCapability），改它会连带改变可调度的账号池。
//
// 失败一律降级为「原样返回上游响应体」：同步链路上 HTTP 200 可能已经由
// keepalive 提交，改报错发不出去；宁可不省带宽，也不能让客户拿不到图。

// imagesAsyncManagedKey 标记「本次请求由异步生图任务托管」。
//
// 异步链路 (/v1/images/*/async) 会用 c.Copy() 重入同步 handler，而它自己在
// ImageTaskService.Complete 里已经无条件调用 ImageResultUploader.Rewrite。
// 不加这个标记的话同一张图会被上传两次，且同步侧那份永远没人引用（孤儿对象）。
const imagesAsyncManagedKey = "images_async_managed"

// MarkImagesAsyncManaged 由异步生图 handler 在重入同步链路前调用。
func MarkImagesAsyncManaged(c *gin.Context) {
	if c != nil {
		c.Set(imagesAsyncManagedKey, true)
	}
}

func imagesAsyncManaged(c *gin.Context) bool {
	if c == nil {
		return false
	}
	managed, _ := c.Get(imagesAsyncManagedKey)
	flag, _ := managed.(bool)
	return flag
}

// ImagesAsyncManaged 供 handler 层判断「本次是异步生图任务对同步链路的重入」。
func ImagesAsyncManaged(c *gin.Context) bool { return imagesAsyncManaged(c) }

// groupSupportsImageReturnURLPlatform 与 admin 侧 groupSupportsImageReturnURL 同义，
// 在网关侧再判一次：分组平台可能在开关打开之后才被改掉。
func groupSupportsImageReturnURLPlatform(platform string) bool {
	return platform == PlatformOpenAI || platform == PlatformGemini
}

// groupWantsImageReturnURL 判断请求所属分组是否开启了生图返回 URL。
func groupWantsImageReturnURL(c *gin.Context) bool {
	group := apiKeyGroup(getAPIKeyFromContext(c))
	if group == nil {
		return false
	}
	return group.ImageReturnURL && groupSupportsImageReturnURLPlatform(group.Platform)
}

// clientRequestedImageURL 仅在客户端显式要求 url 时为真。
// 空值（未传）不算 —— gpt-image-* 的默认是 b64_json，保持默认即保持旧行为。
func clientRequestedImageURL(parsed *OpenAIImagesRequest) bool {
	if parsed == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(parsed.ResponseFormat), "url")
}

// imageStorageUploaderForRequest 三个条件全满足才返回可用的 uploader。
func (s *OpenAIGatewayService) imageStorageUploaderForRequest(
	c *gin.Context,
	parsed *OpenAIImagesRequest,
) (*ImageResultUploader, bool) {
	if s == nil || s.imageStorageResolver == nil {
		return nil, false
	}
	if imagesAsyncManaged(c) {
		return nil, false
	}
	if !clientRequestedImageURL(parsed) || !groupWantsImageReturnURL(c) {
		return nil, false
	}
	uploader, enabled := s.imageStorageResolver()
	if !enabled || uploader == nil {
		return nil, false
	}
	return uploader, true
}

// imageStorageObjectKeyBase 用 client_request_id 作为对象 key 前缀，
// 这样拿到一条 R2 key 可以直接反查 usage_logs / image_generation_records。
// 取不到时回落到 ImageResultUploader 自己的兜底（空串仍能生成 "-0.png"），
// 但正常链路上 ClientRequestID 中间件保证它一定存在。
func imageStorageObjectKeyBase(ctx context.Context, c *gin.Context) string {
	if c != nil && c.Request != nil {
		if v, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if ctx != nil {
		if v, _ := ctx.Value(ctxkey.ClientRequestID).(string); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// scanJSONString 从 s[start] == '"' 开始定位完整 JSON 字符串字面量的结束下标（含右引号）。
// 利用 strings.IndexByte 跳过非引号段，零堆分配，即使字符串含大量 \/ 转义也能全速扫描。
func scanJSONString(s string, start int) (int, bool) {
	if start >= len(s) || s[start] != '"' {
		return start, false
	}
	i := start + 1
	for i < len(s) {
		rel := strings.IndexByte(s[i:], '"')
		if rel < 0 {
			return len(s), false
		}
		q := i + rel
		bs := 0
		for j := q - 1; j > start && s[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			return q + 1, true
		}
		i = q + 1
	}
	return len(s), false
}

func scanJSONComposite(s string, start int) (int, bool) {
	depth := 0
	for i := start; i < len(s); {
		switch s[i] {
		case '"':
			end, ok := scanJSONString(s, i)
			if !ok {
				return len(s), false
			}
			i = end
			continue
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
		i++
	}
	return len(s), false
}

func scanJSONNumber(s string, i int) int {
	i++
	for ; i < len(s); i++ {
		if s[i] <= ' ' || s[i] == ',' || s[i] == ']' || s[i] == '}' {
			return i
		}
	}
	return i
}

func scanJSONLiteral(s string, i int) int {
	i++
	for ; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return i
		}
	}
	return i
}

func scanJSONValue(s string, i int) (end int, kind gjson.Type, ok bool) {
	if i >= len(s) {
		return i, gjson.Null, false
	}
	switch s[i] {
	case '"':
		end, ok = scanJSONString(s, i)
		return end, gjson.String, ok
	case '{', '[':
		end, ok = scanJSONComposite(s, i)
		return end, gjson.JSON, ok
	case 't':
		return scanJSONLiteral(s, i), gjson.True, true
	case 'f':
		return scanJSONLiteral(s, i), gjson.False, true
	case 'n':
		if i+1 < len(s) && s[i+1] != 'u' {
			return scanJSONNumber(s, i), gjson.Number, true
		}
		return scanJSONLiteral(s, i), gjson.Null, true
	case '+', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9', 'i', 'I', 'N':
		return scanJSONNumber(s, i), gjson.Number, true
	default:
		return i, gjson.Null, false
	}
}

// gjsonHexRune4 与 tidwall/gjson 内部 runeit 语义完全一致：非法 4 位十六进制返回 0，零堆分配。
func gjsonHexRune4(s string) rune {
	if len(s) < 4 {
		return 0
	}
	var n rune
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
			return 0
		}
		n = (n << 4) | d
	}
	return n
}

// unescapedJSONStringByteLen 零分配计算去引号后的 JSON 字符串内容经 gjson.unescape 后的精确 UTF-8 字节长度。
// 与 tidwall/gjson@v1.18.0 unescape 逐分支对齐（含 \/、\uXXXX、代理对、非法转义早停）。
func unescapedJSONStringByteLen(inner string) int64 {
	if strings.IndexByte(inner, '\\') < 0 {
		return int64(len(inner))
	}
	var length int64
	var enc [utf8.UTFMax]byte
	for i := 0; i < len(inner); i++ {
		b := inner[i]
		switch {
		default:
			length++
		case b < ' ':
			return length
		case b == '\\':
			i++
			if i >= len(inner) {
				return length
			}
			switch inner[i] {
			default:
				return length
			case '\\', '/', 'b', 'f', 'n', 'r', 't', '"':
				length++
			case 'u':
				if i+5 > len(inner) {
					return length
				}
				r := gjsonHexRune4(inner[i+1:])
				i += 5
				if utf16.IsSurrogate(r) {
					if len(inner[i:]) >= 6 && inner[i] == '\\' && inner[i+1] == 'u' {
						r = utf16.DecodeRune(r, gjsonHexRune4(inner[i+2:]))
						i += 6
					}
				}
				length += int64(utf8.EncodeRune(enc[:], r))
				i--
			}
		}
	}
	return length
}

// jsonUnescapedStringEquals 零分配判断去引号 JSON 键名经 gjson.unescape 后是否等于 target。
func jsonUnescapedStringEquals(inner, target string) bool {
	if strings.IndexByte(inner, '\\') < 0 {
		return inner == target
	}
	pos := 0
	var enc [utf8.UTFMax]byte
	for i := 0; i < len(inner); i++ {
		b := inner[i]
		switch {
		default:
			if pos >= len(target) || target[pos] != b {
				return false
			}
			pos++
		case b < ' ':
			return pos == len(target)
		case b == '\\':
			i++
			if i >= len(inner) {
				return pos == len(target)
			}
			var out byte
			switch inner[i] {
			default:
				return pos == len(target)
			case '\\':
				out = '\\'
			case '/':
				out = '/'
			case 'b':
				out = '\b'
			case 'f':
				out = '\f'
			case 'n':
				out = '\n'
			case 'r':
				out = '\r'
			case 't':
				out = '\t'
			case '"':
				out = '"'
			case 'u':
				if i+5 > len(inner) {
					return pos == len(target)
				}
				r := gjsonHexRune4(inner[i+1:])
				i += 5
				if utf16.IsSurrogate(r) {
					if len(inner[i:]) >= 6 && inner[i] == '\\' && inner[i+1] == 'u' {
						r = utf16.DecodeRune(r, gjsonHexRune4(inner[i+2:]))
						i += 6
					}
				}
				n := utf8.EncodeRune(enc[:], r)
				for j := 0; j < n; j++ {
					if pos >= len(target) || target[pos] != enc[j] {
						return false
					}
					pos++
				}
				i--
				continue
			}
			if pos >= len(target) || target[pos] != out {
				return false
			}
			pos++
		}
	}
	return pos == len(target)
}

// findJSONObjectFieldRaw 零分配在单个 JSON 对象字面量 objRaw 的顶层键中查找首个匹配 fieldName 的原始值切片，
// 语义与 gjson.Get(objRaw, fieldName) 完全对齐（重复键取首个、支持转义键名），
// 但绝不触发 gjson 对含 \/ 或 \uXXXX 长字符串的整串 unescape 堆拷贝。
func findJSONObjectFieldRaw(objRaw, fieldName string) (string, gjson.Type, bool) {
	i := 0
	for i < len(objRaw) && objRaw[i] <= ' ' {
		i++
	}
	if i >= len(objRaw) || objRaw[i] != '{' {
		return "", gjson.Null, false
	}
	i++

	for i < len(objRaw) {
		for i < len(objRaw) && (objRaw[i] <= ' ' || objRaw[i] == ',') {
			i++
		}
		if i >= len(objRaw) || objRaw[i] == '}' {
			return "", gjson.Null, false
		}
		if objRaw[i] != '"' {
			return "", gjson.Null, false
		}
		keyEnd, ok := scanJSONString(objRaw, i)
		if !ok {
			return "", gjson.Null, false
		}
		matched := jsonUnescapedStringEquals(objRaw[i+1:keyEnd-1], fieldName)
		i = keyEnd

		for i < len(objRaw) && objRaw[i] <= ' ' {
			i++
		}
		if i >= len(objRaw) || objRaw[i] != ':' {
			return "", gjson.Null, false
		}
		i++
		for i < len(objRaw) && objRaw[i] <= ' ' {
			i++
		}
		valStart := i
		valEnd, valKind, ok := scanJSONValue(objRaw, i)
		if !ok {
			return "", gjson.Null, false
		}
		if matched {
			return objRaw[valStart:valEnd], valKind, true
		}
		i = valEnd
	}
	return "", gjson.Null, false
}

// gjsonNumberStringLen 与 tidwall/gjson Result.String() 对 Number 类型的格式化长度完全一致。
func gjsonNumberStringLen(raw string) int64 {
	if len(raw) == 0 {
		return 0
	}
	i := 0
	if raw[0] == '-' {
		i++
	}
	allDigits := true
	for ; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return int64(len(raw))
	}
	num, _ := strconv.ParseFloat(raw, 64)
	var buf [64]byte
	return int64(len(strconv.AppendFloat(buf[:0], num, 'f', -1, 64)))
}

// openAIImageB64JSONLength 零分配计算单个 data[i] JSON 对象中 b64_json 字段对应的 gjson String() 字节长度，
// 与直接通过 gjson 取该字段后求 len(String()) 在所有 JSON 值类型与转义形态下严格等价。
func openAIImageB64JSONLength(itemRaw string) int64 {
	rawVal, kind, found := findJSONObjectFieldRaw(itemRaw, "b64_json")
	if !found {
		return 0
	}
	switch kind {
	case gjson.String:
		if len(rawVal) <= 2 {
			return 0
		}
		return unescapedJSONStringByteLen(rawVal[1 : len(rawVal)-1])
	case gjson.True:
		return 4
	case gjson.False:
		return 5
	case gjson.Null:
		return 0
	case gjson.JSON:
		return int64(len(rawVal))
	case gjson.Number:
		return gjsonNumberStringLen(rawVal)
	default:
		return 0
	}
}

// rewriteOpenAIImagesToStorageURL 把响应体里的图片转存对象存储并改写为 url。
//
// 返回值永远可用：任何一步失败都原样返回入参 body（降级为 base64）。
// 调用点必须排在尺寸检测/计费之后 —— OAuth 链路要解 base64 读像素尺寸，
// 提前删掉 b64_json 会让 image_size_source 掉回 default、按 2K 默认价重新计费。
func (s *OpenAIGatewayService) rewriteOpenAIImagesToStorageURL(
	ctx context.Context,
	c *gin.Context,
	parsed *OpenAIImagesRequest,
	body []byte,
) []byte {
	uploader, ok := s.imageStorageUploaderForRequest(c, parsed)
	if !ok {
		return body
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	// 只读零拷贝视图：严格限于本函数预检阶段，不让任何基于 bodyView 的切片逃逸。
	bodyView := unsafe.String(unsafe.SliceData(body), len(body))
	defer runtime.KeepAlive(body)

	// 只处理正常的 images 响应；错误体没有 data 数组，交给下游原样返回。
	data := gjson.Get(bodyView, "data")
	if !data.IsArray() {
		return body
	}
	if limit := uploader.MaxImageBytes(); limit > 0 {
		exceeded := false
		data.ForEach(func(_, item gjson.Result) bool {
			if !item.IsObject() {
				return true
			}
			// base64 解码后约为原长的 3/4，这里按原长比较，偏保守。
			// 零拷贝预检：直接从 item.Raw 定位 b64_json 原始字面量并无分配计算长度，
			// 避免 GetBytes 整数组拷贝以及含 \/ 或 \uXXXX 时的整串 unescape 堆分配。
			if openAIImageB64JSONLength(item.Raw) > limit {
				exceeded = true
				return false
			}
			return true
		})
		if exceeded {
			logger.LegacyPrintf(
				"service.openai_gateway",
				"[OpenAI] Images url-return skipped: payload exceeds object storage limit limit=%d",
				limit,
			)
			return body
		}
	}

	rewritten, err := uploader.Rewrite(ctx, imageStorageObjectKeyBase(ctx, c), body)
	if err != nil {
		// 降级：原样返回 base64。此时 HTTP 200 可能已提交，无法改成错误响应。
		logger.LegacyPrintf(
			"service.openai_gateway",
			"[OpenAI] Images url-return fell back to b64_json err=%s",
			sanitizeUpstreamErrorMessage(err.Error()),
		)
		return body
	}
	if len(rewritten) == 0 {
		return body
	}
	return rewritten
}

// openAIImagesResponseFormatField 是客户端用来要求返回 URL 的标准 OpenAI 参数名。
const openAIImagesResponseFormatField = "response_format"

// stripOpenAIImagesResponseFormatForURLReturn 在分组开启「生图返回 URL」时，
// 把 response_format 从**转发给上游**的请求体里摘掉。
//
// 为什么必须摘：Azure / OpenAI 的 gpt-image-* 系列根本不认这个参数（它是 dall-e 时代的
// 遗留），原样转发会被上游直接 400 `Unknown parameter: 'response_format'`，
// 网关的改写逻辑压根没机会执行。而分组开启这个开关，本身就等于声明「上游没有返回 URL
// 的能力，由网关来补」，所以这个值没有转发的必要。
//
// 只改转发体，不动 parsed.ResponseFormat —— 后者既是改写判据
// （clientRequestedImageURL），又参与账号能力分级（resolveOpenAIImagesCapability），
// 改它会连带收窄可调度账号池。
//
// 任何一步失败都原样返回入参，降级为「照旧转发」而不是让请求失败。
func (s *OpenAIGatewayService) stripOpenAIImagesResponseFormatForURLReturn(
	c *gin.Context,
	parsed *OpenAIImagesRequest,
	body []byte,
	contentType string,
) ([]byte, string) {
	if parsed == nil || strings.TrimSpace(parsed.ResponseFormat) == "" {
		return body, contentType
	}
	if !groupWantsImageReturnURL(c) {
		return body, contentType
	}
	stripped, strippedType, err := stripOpenAIImagesResponseFormatField(body, contentType)
	if err != nil {
		logger.LegacyPrintf(
			"service.openai_gateway",
			"[OpenAI] Images response_format strip skipped err=%s",
			sanitizeUpstreamErrorMessage(err.Error()),
		)
		return body, contentType
	}
	return stripped, strippedType
}

// stripOpenAIImagesResponseFormatField 同时处理 JSON 与 multipart 两种请求体。
func stripOpenAIImagesResponseFormatField(body []byte, contentType string) ([]byte, string, error) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err == nil && strings.EqualFold(mediaType, "multipart/form-data") {
		return stripOpenAIImagesMultipartResponseFormat(body, contentType)
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body, contentType, nil
	}
	if !gjson.GetBytes(body, openAIImagesResponseFormatField).Exists() {
		return body, contentType, nil
	}
	stripped, err := sjson.DeleteBytes(body, openAIImagesResponseFormatField)
	if err != nil {
		return nil, "", fmt.Errorf("delete response_format: %w", err)
	}
	return stripped, contentType, nil
}

// stripOpenAIImagesMultipartResponseFormat 重建 multipart 体并跳过 response_format 字段。
// 结构照搬 rewriteOpenAIImagesMultipartModel，差别是「跳过」而非「改写」，
// 因此要在 CreatePart 之前判断字段名。
func stripOpenAIImagesMultipartResponseFormat(body []byte, contentType string) ([]byte, string, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", fmt.Errorf("parse multipart content-type: %w", err)
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return nil, "", fmt.Errorf("multipart boundary is required")
	}

	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	dropped := false

	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("read multipart body: %w", err)
		}
		// 只丢普通表单字段，不碰同名的文件分片（理论上不存在，防御性判断）。
		if strings.TrimSpace(part.FormName()) == openAIImagesResponseFormatField && part.FileName() == "" {
			dropped = true
			_ = part.Close()
			continue
		}
		target, err := writer.CreatePart(cloneMultipartHeader(part.Header))
		if err != nil {
			_ = part.Close()
			return nil, "", fmt.Errorf("create multipart part: %w", err)
		}
		if _, err := io.Copy(target, part); err != nil {
			_ = part.Close()
			return nil, "", fmt.Errorf("copy multipart part: %w", err)
		}
		_ = part.Close()
	}
	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("finalize multipart body: %w", err)
	}
	if !dropped {
		return body, contentType, nil
	}
	return buffer.Bytes(), writer.FormDataContentType(), nil
}
