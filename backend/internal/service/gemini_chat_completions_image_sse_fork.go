package service

import "github.com/gin-gonic/gin"

// 二开：gemini 平台 /v1/chat/completions 流式请求生图模型时，排队心跳和流内错误的写法保持合并前。
//
// 上游 v0.2.33 改了共享的写出口，客户端收到的字节变了四处：
//
//  1. d38fdb109：等并发槽位时的心跳，从 data: {"type": "ping"} 变成 SSE 注释 ":"；
//  2. 715641950：流内错误帧前面多一行 event: error，message 从 strconv.Quote 转义改成 JSON 编码；
//  3. f05fbb5ff / d38fdb109：只发过心跳、之后换号耗尽，从直接结束变成补一帧错误；
//  4. 8da4f8c47 / b45056f4e / 3b3d5e74b：发过心跳之后遇到余额不足、无可用账号、上游 4xx 等，从接一段裸 JSON
//     （上游 4xx 后面还跟着一帧 Upstream request failed）变成一帧 SSE。
//
// 按「生图链路既有行为逐字节保持」，GatewayHandler.ChatCompletions 在抢用户槽位之前（第一个心跳之前）给生图请求打
// 标记，各写出口看到标记就走合并前的分支。没有标记的请求跟随上游：文本模型、/v1/messages 与 /v1/responses 上的
// 生图模型、上游用例直接调共享函数。
//
// hook 七处，打标记一处、读标记六处：
//   - handler/gateway_handler_chat_completions.go：ChatCompletions 里抢用户槽位的前一行打标记；
//     chatCompletionsErrorResponse、chatCompletionsStreamingAwareError、handleCCFailoverExhausted 各一行；
//   - handler/gateway_helper.go resolveSSEPingFormat：用户槽位和账号槽位的心跳都从这里取格式；
//   - handler/gateway_handler.go handleStreamingAwareErrorWithCode 写帧的那一行，合并前的写法在
//     handler/gemini_chat_completions_image_sse_fork.go；
//   - gemini_chat_completions_compat_service.go writeChatCompletionsError。
//
// 这条链路上其余的写出口不用改：并发超限、选号后的审核拦截、流中途断开都落到 handleStreamingAwareErrorWithCode；
// 会话屏蔽的写法没变；ensureForwardErrorResponse 变的是返回值，只进日志；gatewayForwardErrorAlreadyCommunicated
// 和换号前「写没写过内容」的判断改成不算心跳字节，Forward 前后减掉的一样多，结论不变。
//
// 想让生图跟随上游：删掉打标记的那一行就全部放开，其余六行随后换回上游写法。

const geminiChatLegacyImageSSEContextKey = "sub2api.fork.gemini_chat_legacy_image_sse"

// MarkGeminiChatLegacyImageSSE 给 gemini 平台的生图请求打标记。这时还没选号，models 只有渠道映射前 / 后的名字，
// 靠账号映射才变成生图模型的别名认不出来（生产没有这种映射）；chat 请求体不是 Gemini 格式，不参与判定。
func MarkGeminiChatLegacyImageSSE(c *gin.Context, platform string, models ...string) {
	if c != nil && platform == PlatformGemini && geminiForwardsImageRequest(c, nil, models...) {
		c.Set(geminiChatLegacyImageSSEContextKey, true)
	}
}

// GeminiChatLegacyImageSSE 报告本请求是否带了上面的标记。
func GeminiChatLegacyImageSSE(c *gin.Context) bool {
	return c != nil && c.GetBool(geminiChatLegacyImageSSEContextKey)
}
