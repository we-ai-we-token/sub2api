//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// forkKeepaliveConfig 同时设置独立开关与全站 stream_keepalive_interval，后者只用来证明它不影响这条链路。
func forkKeepaliveConfig(enabled bool, streamKeepaliveInterval int) *config.Config {
	cfg := &config.Config{}
	cfg.Gateway.GeminiChatKeepaliveEnabled = enabled
	cfg.Gateway.StreamKeepaliveInterval = streamKeepaliveInterval
	return cfg
}

// forkGeminiChatStreamFrames 以流式 chat/completions 走 gemini 平台链路，返回客户端收到的 SSE 帧。
// data 帧去掉每次运行都会变的 id / created，便于跨配置逐帧比较。
func forkGeminiChatStreamFrames(t *testing.T, cfg *config.Config, model, upstreamBody string) []string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: cfg}
	body := []byte(`{"model":"` + model + `","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)

	_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiCompatThinkingTestAccount(), body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code)
	var frames []string
	for _, frame := range strings.Split(recorder.Body.String(), "\n\n") {
		if frame == "" {
			continue
		}
		if payload, ok := strings.CutPrefix(frame, "data: "); ok && payload != "[DONE]" {
			for _, volatile := range []string{"id", "created"} {
				payload, err = sjson.Delete(payload, volatile)
				require.NoError(t, err)
			}
			frame = "data: " + payload
		}
		frames = append(frames, frame)
	}
	return frames
}

const forkKeepaliveUpstreamBody = ": keepalive\n\n" +
	`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Thinking hard","thought":true}]}}]}` + "\n\n" +
	": keepalive\n\n" +
	`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Final answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":7}}` + "\n\n"

func forkFrameIndex(frames []string, match func(string) bool) []int {
	var idx []int
	for i, frame := range frames {
		if match(frame) {
			idx = append(idx, i)
		}
	}
	return idx
}

func forkIsKeepaliveFrame(frame string) bool { return strings.HasPrefix(frame, ":") }

func forkIsReasoningFrame(frame string) bool {
	payload, ok := strings.CutPrefix(frame, "data: ")
	return ok && gjson.Get(payload, "choices.0.delta.reasoning_content").Exists()
}

func forkIsContentFrame(frame string) bool {
	payload, ok := strings.CutPrefix(frame, "data: ")
	return ok && gjson.Get(payload, "choices.0.delta.content").String() != ""
}

// 上游每发一行 SSE 注释，客户端就在同一位置收到一个固定的注释帧；其余帧与关闭保活时逐帧相同。
func TestGeminiChatCompatKeepalive_RelaysUpstreamCommentsInPlace(t *testing.T) {
	enabled := forkGeminiChatStreamFrames(t, forkKeepaliveConfig(true, 10), "gemini-4-neon", forkKeepaliveUpstreamBody)
	disabled := forkGeminiChatStreamFrames(t, forkKeepaliveConfig(false, 10), "gemini-4-neon", forkKeepaliveUpstreamBody)

	keepalives := forkFrameIndex(enabled, forkIsKeepaliveFrame)
	require.Len(t, keepalives, 2, "%q", enabled)
	for _, i := range keepalives {
		require.Equal(t, ": keepalive", enabled[i])
	}
	reasoning := forkFrameIndex(enabled, forkIsReasoningFrame)
	content := forkFrameIndex(enabled, forkIsContentFrame)
	require.NotEmpty(t, reasoning, "%q", enabled)
	require.NotEmpty(t, content, "%q", enabled)
	// 第一个注释帧在 role chunk 之后、思考摘要之前；第二个在思考摘要之后、正文之前。
	require.Greater(t, keepalives[0], 0)
	require.Less(t, keepalives[0], reasoning[0])
	require.Greater(t, keepalives[1], reasoning[len(reasoning)-1])
	require.Less(t, keepalives[1], content[0])

	var withoutKeepalive []string
	for _, frame := range enabled {
		if !forkIsKeepaliveFrame(frame) {
			withoutKeepalive = append(withoutKeepalive, frame)
		}
	}
	require.Equal(t, disabled, withoutKeepalive)
	require.Empty(t, forkFrameIndex(disabled, forkIsKeepaliveFrame), "%q", disabled)
	require.Equal(t, "data: [DONE]", enabled[len(enabled)-1])
}

// 独立开关 gateway.gemini_chat_keepalive_enabled 决定写不写，gateway.stream_keepalive_interval 不起作用：
// 关掉独立开关时即使 interval=10 也一帧不写；打开时即使 interval=0 也照写（上游两行注释 → 两帧）。
func TestGeminiChatCompatKeepalive_OwnSwitchIndependentOfStreamKeepaliveInterval(t *testing.T) {
	cases := []struct {
		name           string
		enabled        bool
		interval       int
		wantKeepalives int
	}{
		{name: "switch_on_interval_10", enabled: true, interval: 10, wantKeepalives: 2},
		{name: "switch_on_interval_0", enabled: true, interval: 0, wantKeepalives: 2},
		{name: "switch_off_interval_10", enabled: false, interval: 10, wantKeepalives: 0},
		{name: "switch_off_interval_0", enabled: false, interval: 0, wantKeepalives: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frames := forkGeminiChatStreamFrames(t, forkKeepaliveConfig(tc.enabled, tc.interval), "gemini-4-neon", forkKeepaliveUpstreamBody)
			keepalives := forkFrameIndex(frames, forkIsKeepaliveFrame)
			require.Len(t, keepalives, tc.wantKeepalives, "%q", frames)
			for _, i := range keepalives {
				require.Equal(t, ": keepalive", frames[i])
			}
			require.NotEmpty(t, forkFrameIndex(frames, forkIsReasoningFrame), "%q", frames)
			require.NotEmpty(t, forkFrameIndex(frames, forkIsContentFrame), "%q", frames)
			require.Equal(t, "data: [DONE]", frames[len(frames)-1])
		})
	}
}

// 客户端收到的是固定内容，不把上游注释原文（可能带上游标识）透出去。
func TestGeminiChatCompatKeepalive_WritesFixedComment(t *testing.T) {
	upstreamBody := ": gemini-go-internal build=42\n\n" +
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1}}` + "\n\n"
	frames := forkGeminiChatStreamFrames(t, forkKeepaliveConfig(true, 10), "gemini-4-argon", upstreamBody)
	keepalives := forkFrameIndex(frames, forkIsKeepaliveFrame)
	require.Len(t, keepalives, 1, "%q", frames)
	require.Equal(t, ": keepalive", frames[keepalives[0]])
	require.NotContains(t, strings.Join(frames, "\n\n"), "gemini-go-internal")
}

// 生图模型的流保持原样（生图链路逐字节保持）：上游注释照旧丢弃，不写保活帧。
func TestGeminiChatCompatKeepalive_ImageModelsUnchanged(t *testing.T) {
	upstreamBody := ": keepalive\n\n" +
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"here"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1}}` + "\n\n"
	for _, model := range []string{"gemini-3-pro-image-preview", "gemini-3.1-flash-image-preview", "gemini-nano-banana-2.1"} {
		t.Run(model, func(t *testing.T) {
			frames := forkGeminiChatStreamFrames(t, forkKeepaliveConfig(true, 10), model, upstreamBody)
			require.Empty(t, forkFrameIndex(frames, forkIsKeepaliveFrame), "%q", frames)
		})
	}
}

// keepaliveProbeWriter 记录每次 Flush 时客户端已经收到的全部字节。
type keepaliveProbeWriter struct {
	mu      sync.Mutex
	header  http.Header
	buf     bytes.Buffer
	flushes chan string
}

func (w *keepaliveProbeWriter) Header() http.Header { return w.header }
func (w *keepaliveProbeWriter) WriteHeader(int)     {}
func (w *keepaliveProbeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
func (w *keepaliveProbeWriter) Flush() {
	w.mu.Lock()
	snapshot := w.buf.String()
	w.mu.Unlock()
	w.flushes <- snapshot
}

// 直接验证要修的问题：上游还在思考（只发注释、没有任何 data 行）时，客户端已经收到并被 flush 了字节。
func TestGeminiChatCompatKeepalive_ClientGetsBytesWhileUpstreamThinks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pr, pw := io.Pipe()
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       pr,
	}}}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: forkKeepaliveConfig(true, 10)}
	body := []byte(`{"model":"gemini-4-neon","stream":true,"reasoning_effort":"xhigh","messages":[{"role":"user","content":"hard problem"}]}`)
	probe := &keepaliveProbeWriter{header: http.Header{}, flushes: make(chan string, 256)}
	c, _ := gin.CreateTestContext(probe)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))

	done := make(chan error, 1)
	go func() {
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiCompatThinkingTestAccount(), body)
		done <- err
	}()

	waitFlush := func(want string) string {
		deadline := time.After(5 * time.Second)
		for {
			select {
			case snapshot := <-probe.flushes:
				if strings.Contains(snapshot, want) {
					return snapshot
				}
			case <-deadline:
				t.Fatalf("no flush containing %q", want)
			}
		}
	}

	// 两轮思考静默期，每轮只有一行上游注释。
	for round := 1; round <= 2; round++ {
		_, err := io.WriteString(pw, ": keepalive\n\n")
		require.NoError(t, err)
		snapshot := waitFlush(strings.Repeat(": keepalive\n\n", round))
		require.NotContains(t, snapshot, "Final answer")
		require.Equal(t, round, strings.Count(snapshot, ": keepalive\n\n"))
	}

	_, err := io.WriteString(pw, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Final answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2}}`+"\n\n")
	require.NoError(t, err)
	require.NoError(t, pw.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("forward did not finish")
	}
	probe.mu.Lock()
	out := probe.buf.String()
	probe.mu.Unlock()
	require.Contains(t, out, "Final answer")
	require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), out)
}

var errForkKeepaliveWrite = errors.New("client gone")

type forkKeepaliveCountingFlusher struct{ n int }

func (f *forkKeepaliveCountingFlusher) Flush() { f.n++ }

type forkKeepaliveFailingWriter struct{ writes int }

func (w *forkKeepaliveFailingWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errForkKeepaliveWrite
}

// 读上游出错时的残行（哪怕以 ":" 开头）不写；非注释行不写；EOF 时的完整注释行照写。
func TestGeminiChatKeepaliveRelay_OnlyCompleteCommentLines(t *testing.T) {
	var out bytes.Buffer
	flusher := &forkKeepaliveCountingFlusher{}
	relay := &geminiChatKeepaliveRelay{w: &out, flusher: flusher}

	relay.observe(": keep", errors.New("connection reset"))
	relay.observe("event: ping", nil)
	relay.observe("", nil)
	require.Empty(t, out.String())
	require.Zero(t, flusher.n)

	relay.observe(": keepalive", nil)
	relay.observe(":", io.EOF)
	require.Equal(t, ": keepalive\n\n: keepalive\n\n", out.String())
	require.Equal(t, 2, flusher.n)
}

// 写失败后只记标记、不再尝试写，也不 flush；断开与计费交给原有的读上游错误处理。
func TestGeminiChatKeepaliveRelay_StopsAfterWriteFailure(t *testing.T) {
	writer := &forkKeepaliveFailingWriter{}
	flusher := &forkKeepaliveCountingFlusher{}
	relay := &geminiChatKeepaliveRelay{w: writer, flusher: flusher}

	relay.observe(": keepalive", nil)
	relay.observe(": keepalive", nil)
	require.Equal(t, 1, writer.writes)
	require.Zero(t, flusher.n)
	require.True(t, relay.failed)

	var nilRelay *geminiChatKeepaliveRelay
	require.NotPanics(t, func() { nilRelay.observe(": keepalive", nil) })
}

// 只有 ForwardAsChatCompletions 标记过、且开关打开的请求才转发。
func TestNewGeminiChatKeepaliveRelay_Gating(t *testing.T) {
	gin.SetMode(gin.TestMode)
	flusher := &forkKeepaliveCountingFlusher{}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.Nil(t, newGeminiChatKeepaliveRelay(c, forkKeepaliveConfig(true, 10), flusher), "unmarked request")
	c.Set(geminiChatCompatKeepaliveContextKey, true)
	require.NotNil(t, newGeminiChatKeepaliveRelay(c, forkKeepaliveConfig(true, 10), flusher))
	require.NotNil(t, newGeminiChatKeepaliveRelay(c, forkKeepaliveConfig(true, 0), flusher), "stream_keepalive_interval=0 does not matter")
	require.Nil(t, newGeminiChatKeepaliveRelay(c, forkKeepaliveConfig(false, 10), flusher), "disabled by own switch")
	require.Nil(t, newGeminiChatKeepaliveRelay(c, &config.Config{}, flusher), "zero-value config")
	require.Nil(t, newGeminiChatKeepaliveRelay(c, nil, flusher), "nil config")
	c.Set(geminiChatCompatKeepaliveContextKey, false)
	require.Nil(t, newGeminiChatKeepaliveRelay(c, forkKeepaliveConfig(true, 10), flusher), "image request")
}
