//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 二开：图片条目停在 status=generating、但已带着 result 时按成品计张（isPartialOpenAIImageOutputItem 里的
// 二开分支）。上游 v0.2.33（3b3d5e74b）把 generating 一律当部分图，/v1/responses 非流式直接数上游原文，
// 于是客户拿到了图、账上却是 0 张，按文本 token 收费。

func imageOutputAccountingForkItem(status, extra string) string {
	return `{"id":"ig_1","type":"image_generation_call","status":"` + status + `",` + extra + `"size":"1024x1024","output_format":"png"}`
}

func TestImageOutputAccountingFork_GeneratingWithResultIsFinal(t *testing.T) {
	const result = `"result":"aGVsbG8=",`
	for _, tc := range []struct {
		name string
		item string
		want int
	}{
		{"completed", imageOutputAccountingForkItem("completed", result), 1},
		{"generating_with_result", imageOutputAccountingForkItem("generating", result), 1},
		{"generating_without_result", imageOutputAccountingForkItem("generating", ``), 0},
		{"generating_with_blank_result", imageOutputAccountingForkItem("generating", `"result":" ",`), 0},
		{"generating_partial_preview", imageOutputAccountingForkItem("generating", result+`"partial_image_b64":"aGVsbG8=",`), 0},
		// 以下跟随上游（image_output_accounting_test.go 钉着）。
		{"in_progress_with_result", imageOutputAccountingForkItem("in_progress", result), 0},
		{"partial_image_with_result", imageOutputAccountingForkItem("partial_image", result), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := `data: {"type":"response.output_item.done","item":` + tc.item + `}` + "\n\n"
			completed := `data: {"type":"response.completed","response":{"id":"resp_1","output":[` + tc.item + `]}}` + "\n\n"
			require.Equal(t, tc.want, countOpenAIImageOutputsFromSSEBody(done))
			require.Equal(t, tc.want, countOpenAIImageOutputsFromSSEBody(completed))
			require.Equal(t, tc.want, countOpenAIImageOutputsFromSSEBody(done+completed), "同一张图在 done 和终态里各出现一次，只计 1 张")
			require.Equal(t, tc.want, countOpenAIResponseImageOutputsFromJSONBytes([]byte(`{"id":"resp_1","output":[`+tc.item+`]}`)))
		})
	}
}

// 从 Forward 走完整条链路：非流式恢复计 1 张，流式（先归一化再计数）不会重复计。
func TestImageOutputAccountingFork_ForwardCountsGeneratingImageOnce(t *testing.T) {
	item := imageOutputAccountingForkItem("generating", `"result":"aGVsbG8=",`)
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
					require.Contains(t, rec.Body.String(), "aGVsbG8=", "客户拿到了图")
					if !stream {
						require.Equal(t, "aGVsbG8=", gjson.Get(rec.Body.String(), "output.0.result").String())
					}
				})
			}
		}
	}
}
