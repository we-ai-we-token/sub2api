package handler

import (
	"runtime"
	"strings"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/tidwall/gjson"
)

// geminiNativeInflightEstimate 二开：Gemini 原生 generateContent 的在途预留估算入参。
//
// 保留上游的 token 口径（渠道/分组按次价、按图价、token 价卡下它都与计费同口径），只修两处：
//  1. 生图模型（同时检查映射前 requestModel 与映射后 mappedModel，避免别名漏判）的参考图
//     base64 inlineData 不计入 BodyBytes，同时透传 ImageSize 并开启 ImageAllow8K 以支持 8K 估算。
//     上游按 len(body)/4 折算输入 token，几 MB 参考图会把估算顶到 200k 输入
//     token 上限（pro 约 $0.50，实扣 $0.134–0.268），高并发中转 key 的余额落在区间内就被
//     误报余额不足；参考图实际只按几百个图像 token 计费。
//  2. Model 传映射前的请求模型：估算器自己解析渠道映射、按计费来源选价
//     （inflightBillingModelCandidates），与其他 handler 一致。
//
// 不改用图片口径（InflightEstimateImage）：上游该分支总拿默认图片单价与按次价取最大，
// 按次价低于官方价的 gemini 分组会被高估数倍，token 价卡分组更是高估几十倍。
func geminiNativeInflightEstimate(requestModel, mappedModel string, body []byte) service.InflightEstimateRequest {
	req := tokenInflightEstimate(requestModel, body)
	if service.IsGeminiImagesPassthroughModel(requestModel) || service.IsGeminiImagesPassthroughModel(mappedModel) {
		req.BodyBytes -= geminiInlineDataBytes(body)
		if req.BodyBytes < 0 {
			req.BodyBytes = 0
		}
		req.ImageSize = service.ExtractGeminiImageInputSize(body)
		req.ImageAllow8K = true
	}
	return req
}

// geminiInlineDataBytes 零拷贝统计请求体 contents[].parts[] 里 inlineData / inline_data 的 base64 原始字节数，
// 避免在数 MB 参考图上因 gjson.GetBytes 或 \/ 反转义产生整包堆拷贝。
func geminiInlineDataBytes(body []byte) int {
	if len(body) == 0 {
		return 0
	}
	bodyView := unsafe.String(unsafe.SliceData(body), len(body))
	defer runtime.KeepAlive(body)

	total := 0
	gjson.Get(bodyView, "contents").ForEach(func(_, content gjson.Result) bool {
		content.Get("parts").ForEach(func(_, part gjson.Result) bool {
			if !part.IsObject() {
				return true
			}
			for _, field := range []string{"inlineData", "inline_data"} {
				mediaRaw, ok := findGeminiRawJSONObjectField(part.Raw, field)
				if !ok {
					continue
				}
				if dataRaw, ok := findGeminiRawJSONObjectField(mediaRaw, "data"); ok {
					total += len(dataRaw)
				}
			}
			return true
		})
		return true
	})
	return total
}

// findGeminiRawJSONObjectField 零分配在 JSON 对象字面量 objRaw 顶层查找首个匹配 fieldName 的原始值片段，
// 不触发 gjson 对含 \/ 或 \uXXXX 长字符串的整串反转义。
func findGeminiRawJSONObjectField(objRaw, fieldName string) (string, bool) {
	i := 0
	for i < len(objRaw) && objRaw[i] <= ' ' {
		i++
	}
	if i >= len(objRaw) || objRaw[i] != '{' {
		return "", false
	}
	i++

	for i < len(objRaw) {
		for i < len(objRaw) && (objRaw[i] <= ' ' || objRaw[i] == ',') {
			i++
		}
		if i >= len(objRaw) || objRaw[i] == '}' {
			return "", false
		}
		if objRaw[i] != '"' {
			return "", false
		}
		keyEnd, ok := scanGeminiRawJSONString(objRaw, i)
		if !ok {
			return "", false
		}
		keyInner := objRaw[i+1 : keyEnd-1]
		var matched bool
		if strings.IndexByte(keyInner, '\\') < 0 {
			matched = keyInner == fieldName
		} else {
			matched = gjson.Parse(objRaw[i:keyEnd]).String() == fieldName
		}
		i = keyEnd

		for i < len(objRaw) && objRaw[i] <= ' ' {
			i++
		}
		if i >= len(objRaw) || objRaw[i] != ':' {
			return "", false
		}
		i++
		for i < len(objRaw) && objRaw[i] <= ' ' {
			i++
		}
		valStart := i
		valEnd, ok := scanGeminiRawJSONValue(objRaw, i)
		if !ok {
			return "", false
		}
		if matched {
			return objRaw[valStart:valEnd], true
		}
		i = valEnd
	}
	return "", false
}

func scanGeminiRawJSONString(s string, start int) (int, bool) {
	if start >= len(s) || s[start] != '"' {
		return 0, false
	}
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
			if i >= len(s) {
				return 0, false
			}
		case '"':
			return i + 1, true
		}
	}
	return 0, false
}

func scanGeminiRawJSONValue(s string, start int) (int, bool) {
	if start >= len(s) {
		return 0, false
	}
	switch s[start] {
	case '"':
		return scanGeminiRawJSONString(s, start)
	case '{', '[':
		depth := 0
		for i := start; i < len(s); i++ {
			switch s[i] {
			case '"':
				end, ok := scanGeminiRawJSONString(s, i)
				if !ok {
					return 0, false
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return 0, false
	default:
		i := start
		for i < len(s) && s[i] > ' ' && s[i] != ',' && s[i] != '}' && s[i] != ']' {
			i++
		}
		if i == start {
			return 0, false
		}
		return i, true
	}
}
