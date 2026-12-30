package handler

import (
	"fmt"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 二开：gemini 平台 /v1/chat/completions 流式请求生图模型时，排队心跳和流内错误的写法保持合并前。背景与全部 hook 行
// 见 service/gemini_chat_completions_image_sse_fork.go。

// writeGatewayStreamErrorEvent 是 GatewayHandler.handleStreamingAwareErrorWithCode 写流内错误帧的那一行。带标记的
// 请求照合并前的代码写：没有 event 行，message 用 strconv.Quote 转义，也不管客户端是否已经收到过 event: error；
// 其余请求写上游拼好的 errorData。
func writeGatewayStreamErrorEvent(c *gin.Context, errType, code, message, errorData string) error {
	if !service.GeminiChatLegacyImageSSE(c) {
		return writeErrorEvent(c.Writer, errorData)
	}
	errorCode := ""
	if code != "" {
		errorCode = `,"code":` + strconv.Quote(code)
	}
	_, err := fmt.Fprint(c.Writer, `data: {"type":"error","error":{"type":`+strconv.Quote(errType)+errorCode+`,"message":`+strconv.Quote(message)+`}}`+"\n\n")
	return err
}
