//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：/v1/responses 非流式出图停在 status=generating、但已带着 result 时按成品计张
// （image_output_accounting_fork.go）。上游 v0.2.33（3b3d5e74b）把 generating 一律当部分图，这四个出口直接数
// 上游原文，于是客户拿到了图、账上却是 0 张，按文本 token 收费。其余链路跟随上游。

const imageOutputAccountingForkResult = `"result":"aGVsbG8=",`

func imageOutputAccountingForkItem(status, extra string) string {
	return `{"id":"ig_1","type":"image_generation_call","status":"` + status + `",` + extra + `"size":"1024x1024","output_format":"png"}`
}

func TestImageOutputAccountingFork_NonStreamResponsesHelpers(t *testing.T) {
	for _, tc := range []struct {
		name string
		item string
		want int
	}{
		{"completed", imageOutputAccountingForkItem("completed", imageOutputAccountingForkResult), 1},
		{"generating_with_result", imageOutputAccountingForkItem("generating", imageOutputAccountingForkResult), 1},
		{"generating_without_result", imageOutputAccountingForkItem("generating", ``), 0},
		{"generating_with_blank_result", imageOutputAccountingForkItem("generating", `"result":" ",`), 0},
		{"generating_with_url_only", imageOutputAccountingForkItem("generating", `"url":"https://img.test/a.png",`), 0},
		{"generating_partial_preview", imageOutputAccountingForkItem("generating", imageOutputAccountingForkResult+`"partial_image_b64":"aGVsbG8=",`), 0},
		{"generating_partial_index", imageOutputAccountingForkItem("generating", imageOutputAccountingForkResult+`"partial_image_index":0,`), 0},
		// 以下跟随上游（image_output_accounting_test.go 钉着）。
		{"in_progress_with_result", imageOutputAccountingForkItem("in_progress", imageOutputAccountingForkResult), 0},
		{"partial_image_with_result", imageOutputAccountingForkItem("partial_image", imageOutputAccountingForkResult), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sizes []string
			if tc.want > 0 {
				sizes = []string{"1024x1024"}
			}
			done := `data: {"type":"response.output_item.done","item":` + tc.item + `}` + "\n\n"
			completed := `data: {"type":"response.completed","response":{"id":"resp_1","output":[` + tc.item + `]}}` + "\n\n"
			// done+completed：同一张图在两个事件里各出现一次，只计 1 张。
			for _, body := range []string{done, completed, done + completed} {
				require.Equal(t, tc.want, countOpenAIImageOutputsFromSSEBody(body))
				require.Equal(t, sizes, collectOpenAIImageOutputSizesFromSSEBody(body))
			}
			outputs := openAIResponsesNonStreamOutputsFromJSONBytes([]byte(`{"id":"resp_1","output":[` + tc.item + `]}`))
			require.Equal(t, tc.want, outputs.Count())
			require.Equal(t, sizes, outputs.Sizes())
		})
	}
}

// 除了上面四个出口，generating 都跟随上游、不计张：共享计数器、Grok 生图用的 JSON 函数、WS passthrough，以及 chat /
// messages 经 Responses 桥（客户端收不到图）。期望值在没有二开 hook 的合并提交 d3c77799a 上实跑核对过。
func TestImageOutputAccountingFork_OtherRoutesFollowUpstream(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   int
	}{{"completed", 1}, {"generating", 0}, {"in_progress", 0}} {
		item := imageOutputAccountingForkItem(tc.status, imageOutputAccountingForkResult)
		done := `{"type":"response.output_item.done","output_index":0,"item":` + item + `}`
		completed := `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.5","status":"completed","output":[` + item + `],"usage":{"input_tokens":20,"output_tokens":10}}}`

		t.Run("shared_counter/"+tc.status, func(t *testing.T) {
			counter := newOpenAIImageOutputCounter()
			counter.AddSSEData([]byte(done))
			counter.AddSSEData([]byte(completed))
			require.Equal(t, tc.want, counter.Count())
			require.Equal(t, tc.want, countOpenAIResponseImageOutputsFromJSONBytes([]byte(`{"output":[`+item+`]}`)))
			require.Len(t, collectOpenAIResponseImageOutputSizesFromJSONBytes([]byte(`{"output":[`+item+`]}`)), tc.want)
		})

		t.Run("ws_passthrough/"+tc.status, func(t *testing.T) {
			tracker := newOpenAIWSPassthroughImageTracker()
			tracker.Observe(coderws.MessageText, []byte(done))
			tracker.Observe(coderws.MessageText, []byte(completed))
			count, _ := tracker.CompleteTurn()
			require.Equal(t, tc.want, count)
		})

		svc := &OpenAIGatewayService{}
		account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		for name, forward := range map[string]func(*http.Response, *gin.Context) (*OpenAIForwardResult, error){
			"chat_buffered": func(resp *http.Response, c *gin.Context) (*OpenAIForwardResult, error) {
				return svc.handleChatBufferedStreamingResponse(resp, c, account, "gpt-5.5", "gpt-5.5", "gpt-5.5", time.Now())
			},
			"chat_streaming": func(resp *http.Response, c *gin.Context) (*OpenAIForwardResult, error) {
				return svc.handleChatStreamingResponse(resp, c, account, "gpt-5.5", "gpt-5.5", "gpt-5.5", time.Now(), 64)
			},
			"messages_buffered": func(resp *http.Response, c *gin.Context) (*OpenAIForwardResult, error) {
				return svc.handleAnthropicBufferedStreamingResponse(resp, c, account, "gpt-5.5", "gpt-5.5", "gpt-5.5", time.Now())
			},
			"messages_streaming": func(resp *http.Response, c *gin.Context) (*OpenAIForwardResult, error) {
				return svc.handleAnthropicStreamingResponse(resp, c, account, "gpt-5.5", "gpt-5.5", "gpt-5.5", time.Now())
			},
		} {
			t.Run(name+"/"+tc.status, func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				result, err := forward(&http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: " + done + "\n\ndata: " + completed + "\n\ndata: [DONE]\n\n")),
				}, c)
				require.NoError(t, err)
				require.Equal(t, tc.want, result.ImageCount)
				require.NotContains(t, rec.Body.String(), "aGVsbG8=", "客户端收不到图")
			})
		}
	}
}

// 从 Forward 走完整条链路：非流式四个出口（上游回 SSE / JSON × 透传与否）恢复计 1 张、尺寸也在；流式先归一化
// 再计数，不会重复计。
func TestImageOutputAccountingFork_ForwardCountsGeneratingImageOnce(t *testing.T) {
	item := imageOutputAccountingForkItem("generating", imageOutputAccountingForkResult)
	sse := func(output string) string {
		return `data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}` + "\n\n" +
			`data: {"type":"response.output_item.done","output_index":0,"item":` + item + `}` + "\n\n" +
			`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":` + output + `,"usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150}}}` + "\n\n"
	}
	upstreams := map[string]struct{ contentType, body string }{
		"sse_output_empty": {"text/event-stream", sse(`[]`)},
		"sse_output_full":  {"text/event-stream", sse(`[` + item + `]`)},
		"json":             {"application/json", `{"id":"resp_1","object":"response","status":"completed","output":[` + item + `],"usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150}}`},
	}
	oauth := func(extra map[string]any) *Account {
		account := directImagesTestAccount()
		account.Extra = extra
		return account
	}
	apiKey := func(extra map[string]any) *Account {
		account := newOpenAIImagesAPIKeyAccount()
		extra["openai_responses_supported"] = true
		account.Extra = extra
		return account
	}
	for _, kind := range []struct {
		name    string
		model   string
		account func(map[string]any) *Account
		extra   func() map[string]any
	}{
		{"oauth", "gpt-6.1-sol", oauth, func() map[string]any { return map[string]any{} }},
		{"oauth_passthrough", "gpt-6.1-sol", oauth, func() map[string]any { return map[string]any{"openai_passthrough": true} }},
		{"api_key", "gpt-5.5", apiKey, func() map[string]any { return map[string]any{} }},
		{"api_key_passthrough", "gpt-5.5", apiKey, func() map[string]any { return map[string]any{"openai_passthrough": true} }},
	} {
		for _, stream := range []bool{false, true} {
			for name, upstream := range upstreams {
				if stream && name == "json" {
					continue
				}
				t.Run(kind.name+map[bool]string{true: "/stream/", false: "/non_stream/"}[stream]+name, func(t *testing.T) {
					gin.SetMode(gin.TestMode)
					body := []byte(`{"model":"` + kind.model + `","stream":` + map[bool]string{true: "true", false: "false"}[stream] +
						`,"instructions":"x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"draw a cat"}]}],"tools":[{"type":"image_generation","size":"1024x1024"}]}`)
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
					c.Request.Header.Set("Content-Type", "application/json")
					svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {upstream.contentType}},
						Body:       io.NopCloser(strings.NewReader(upstream.body)),
					}})

					result, err := svc.Forward(context.Background(), c, kind.account(kind.extra()), body)

					require.NoError(t, err)
					require.Equal(t, 1, result.ImageCount)
					require.Equal(t, []string{"1024x1024"}, result.ImageOutputSizes)
					require.Contains(t, rec.Body.String(), "aGVsbG8=", "客户拿到了图")
					if !stream {
						require.Equal(t, "aGVsbG8=", gjson.Get(rec.Body.String(), "output.0.result").String())
					}
				})
			}
		}
	}
}

func TestImageOutputAccountingForkHookLines(t *testing.T) {
	// 上游回 JSON 的两个出口：共享的 JSON 计数函数 Grok 生图也在用，所以改在出口。
	for _, file := range []string{"openai_gateway_response_handling.go", "openai_gateway_passthrough.go"} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(src), "openAIResponsesNonStreamOutputsFromJSONBytes(body).Count(),"), file)
		require.Equal(t, 1, strings.Count(string(src), "openAIResponsesNonStreamOutputsFromJSONBytes(body).Sizes(),"), file)
		require.NotContains(t, string(src), "OpenAIResponseImageOutputsFromJSONBytes(", file)
		require.NotContains(t, string(src), "OpenAIResponseImageOutputSizesFromJSONBytes(", file)
	}

	// 上游回 SSE 的两个出口：放行写在两个辅助函数里，前提是除了这两个出口没有别的调用者。上游以后多一个
	// 调用者，先看它该不该跟着放行。
	src, err := os.ReadFile("image_output_accounting.go")
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(src), "counter := newOpenAIResponsesNonStreamOutputCounter()"))
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	callers := map[string]int{}
	helper := regexp.MustCompile(`\b(countOpenAIImageOutputsFromSSEBody|collectOpenAIImageOutputSizesFromSSEBody)\(`)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, line := range strings.Split(string(src), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "//") && !strings.HasPrefix(line, "func ") && helper.MatchString(line) {
				callers[file]++
			}
		}
	}
	require.Equal(t, map[string]int{"openai_gateway_response_handling.go": 2, "openai_gateway_passthrough.go": 2}, callers)
}
