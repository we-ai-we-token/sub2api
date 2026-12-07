package service

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
)

// 二开：gemini 平台 /v1/chat/completions 与 /v1/responses 流式响应的保活（两者共用
// handleOpenAIStreamingResponseFromGemini，保活在那里接入）。
//
// gemini-go 在模型思考期间每 15 秒发一行 SSE 注释（": keepalive"），原生 /v1beta 会原样转发；
// 但 OpenAI 格式的流式转换只处理 "data:" 行，注释被丢弃，Gemini 4 难题可能思考 5 分钟以上，
// 期间客户端一个字节都收不到，容易被客户端自己的读超时断开。
//
// 这里在上游每来一行注释时，给客户端写一个固定的注释帧并 flush（OpenAI 兼容 SDK 都按 SSE 规范
// 忽略注释行；OpenAI / Antigravity / Anthropic 上游转 chat/completions 的链路本来就会发注释帧）。
// 写固定内容而不是原样转发，避免把上游注释原文透给客户端。
//
//   - 节奏跟随上游（gemini-go 15 秒一行），上游每来一行注释写一帧；
//     独立开关 gateway.gemini_chat_keepalive_enabled（env GATEWAY_GEMINI_CHAT_KEEPALIVE_ENABLED，默认 true），
//     不看 gateway.stream_keepalive_interval（那个还管 OpenAI / Antigravity 等链路的保活，两者互不影响）。
//   - 只在 geminiChatCompatApplyForkRequestPolicy / geminiResponsesCompatApplyForkRequestPolicy
//     标记过的请求上生效（生图模型不标记，保持原样）。
//   - 写失败只记一个标记、不再写，不改原有的断开与计费判定：客户端断开会取消请求 ctx，
//     下一次读上游时走原来的错误处理。
//   - 读上游出错时的残行不处理（与原生 /v1beta 的处理一致）。
const geminiChatCompatKeepaliveContextKey = "fork_gemini_chat_compat_keepalive"

const geminiChatCompatKeepaliveFrame = ": keepalive\n\n"

type geminiChatKeepaliveRelay struct {
	w       io.Writer
	flusher http.Flusher
	failed  bool
}

// newGeminiChatKeepaliveRelay 返回 nil 表示本次请求不转发保活（nil 接收者上的 observe 是空操作）。
func newGeminiChatKeepaliveRelay(c *gin.Context, cfg *config.Config, flusher http.Flusher) *geminiChatKeepaliveRelay {
	if c == nil || cfg == nil || flusher == nil || !cfg.Gateway.GeminiChatKeepaliveEnabled {
		return nil
	}
	if !c.GetBool(geminiChatCompatKeepaliveContextKey) {
		return nil
	}
	return &geminiChatKeepaliveRelay{w: c.Writer, flusher: flusher}
}

// observe 处理读循环里一行非 data 的上游内容（已去掉行尾换行）。
func (r *geminiChatKeepaliveRelay) observe(line string, readErr error) {
	if r == nil || r.failed {
		return
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return
	}
	if !strings.HasPrefix(line, ":") {
		return
	}
	if _, err := io.WriteString(r.w, geminiChatCompatKeepaliveFrame); err != nil {
		r.failed = true
		return
	}
	r.flusher.Flush()
}
