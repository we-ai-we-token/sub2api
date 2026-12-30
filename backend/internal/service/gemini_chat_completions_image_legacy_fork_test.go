//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	forkGeminiImageGroundingResp = `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}},{"text":"A red fox lives in forests."}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["red fox habitat"],"groundingChunks":[{"web":{"uri":"https://a.test/fox","title":"Fox"}}],"groundingSupports":[{"segment":{"startIndex":0,"endIndex":26,"text":"A red fox lives in forests."},"groundingChunkIndices":[0]}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1290,"totalTokenCount":1300}}`
	forkGeminiImageCachedResp    = `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":64,"candidatesTokenCount":1290,"totalTokenCount":1390}}`
)

// forkGeminiChatRoundTrip 走一遍 gemini chat/completions，上游回 respJSON（按账号与 stream 包装成
// JSON / SSE / Code Assist），返回发给上游的请求体、客户端响应体与结果。
func forkGeminiChatRoundTrip(t *testing.T, account *Account, body, respJSON string) (sent []byte, clientBody string, result *ForwardResult) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	codeAssist := account.Type == AccountTypeOAuth && account.GetCredential("project_id") != ""
	respBody := respJSON
	if codeAssist {
		respBody = `{"response":` + respBody + `}`
	}
	contentType := "application/json"
	if codeAssist || gjson.Get(body, "stream").Bool() {
		respBody = "data: " + respBody + "\n\n"
		contentType = "text/event-stream"
	}
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
	}}}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}, tokenProvider: &GeminiTokenProvider{}}
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", []byte(body))
	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, upstream.requestBodies, 1)
	return upstream.requestBodies[0], recorder.Body.String(), result
}

// 期望值来自合并前（backup/release-before-v0.2.28）实跑的客户端响应（两棵树比对 CHV_grounding /
// CHV_cached / CHM_tools_google_search 的 pre 侧），手写钉死。
func TestGeminiChatImageLegacyResponseFork(t *testing.T) {
	for name, newAccount := range forkGeminiChatAccounts() {
		t.Run(name+"/grounding_non_stream", func(t *testing.T) {
			_, out, _ := forkGeminiChatRoundTrip(t, newAccount(), `{"model":"gemini-3-pro-image-preview","messages":[{"role":"user","content":"draw a red fox"}],"reasoning_effort":"high"}`, forkGeminiImageGroundingResp)
			require.NotContains(t, out, "annotations")
			require.NotContains(t, out, "url_citation")
			require.Equal(t, "![image](data:image/png;base64,aGVsbG8=)A red fox lives in forests.", gjson.Get(out, "choices.0.message.content").String())
			require.JSONEq(t, `{"prompt_tokens":10,"completion_tokens":1290,"total_tokens":1300}`, gjson.Get(out, "usage").Raw)
			require.Equal(t, `{"role":"assistant","content":"![image](data:image/png;base64,aGVsbG8=)A red fox lives in forests."}`, gjson.Get(out, "choices.0.message").Raw)
		})
		t.Run(name+"/grounding_stream", func(t *testing.T) {
			_, out, _ := forkGeminiChatRoundTrip(t, newAccount(), `{"model":"gemini-3-pro-image-preview","messages":[{"role":"user","content":"draw a red fox"}],"stream":true}`, forkGeminiImageGroundingResp)
			require.NotContains(t, out, "annotations")
			require.Contains(t, out, `"delta":{"content":"A red fox lives in forests."}`)
			require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"))
		})
		t.Run(name+"/cached_non_stream", func(t *testing.T) {
			_, out, result := forkGeminiChatRoundTrip(t, newAccount(), `{"model":"gemini-3-pro-image-preview","messages":[{"role":"user","content":"draw a red fox"}],"reasoning_effort":"high"}`, forkGeminiImageCachedResp)
			if name == "oauth_code_assist" {
				// Code Assist 走 collectGeminiSSE + usageOverride，合并前就总写 cache_read_input_tokens。
				require.JSONEq(t, `{"prompt_tokens":100,"completion_tokens":1290,"total_tokens":1390,"prompt_tokens_details":{"cached_tokens":64}}`, gjson.Get(out, "usage").Raw)
			} else {
				require.Equal(t, `{"prompt_tokens":36,"completion_tokens":1290,"total_tokens":1326}`, gjson.Get(out, "usage").Raw)
			}
			// 计费口径不变
			require.Equal(t, 36, result.Usage.InputTokens)
			require.Equal(t, 64, result.Usage.CacheReadInputTokens)
			require.Equal(t, 1290, result.Usage.OutputTokens)
		})
	}

	// 文本模型照走上游：grounding 输出 annotations，缓存计入 prompt_tokens。
	t.Run("text_model_follows_upstream", func(t *testing.T) {
		_, out, _ := forkGeminiChatRoundTrip(t, geminiCompatThinkingTestAccount(), `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"fox"}]}`, forkGeminiImageGroundingResp)
		require.Contains(t, out, `"url_citation"`)
		_, out, _ = forkGeminiChatRoundTrip(t, geminiCompatThinkingTestAccount(), `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"fox"}]}`, forkGeminiImageCachedResp)
		require.Equal(t, int64(64), gjson.Get(out, "usage.prompt_tokens_details.cached_tokens").Int())
		require.Equal(t, int64(100), gjson.Get(out, "usage.prompt_tokens").Int())
		_, out, _ = forkGeminiChatRoundTrip(t, geminiCompatThinkingTestAccount(), `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"fox"}],"stream":true}`, forkGeminiImageGroundingResp)
		require.Contains(t, out, `"annotations"`)
	})
}

// 合并前 chat tools 里只有 type 恰好是 web_search 的会变成 googleSearch；web_search_preview /
// google_search / web_search_options 都被丢弃。
func TestGeminiChatImageLegacyWebSearchToolsFork(t *testing.T) {
	ok := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`
	hasSearch := func(sent []byte) bool {
		return strings.Contains(string(sent), "googleSearch") || strings.Contains(string(sent), "google_search")
	}
	fn := `{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}`
	cases := []struct {
		name       string
		model      string
		extra      string
		wantSearch bool
	}{
		{"image/google_search_dropped", "gemini-3-pro-image-preview", `,"tools":[{"type":"google_search"}]`, false},
		{"image/web_search_preview_dropped", "gemini-3-pro-image-preview", `,"tools":[{"type":"web_search_preview"}]`, false},
		{"image/web_search_options_ignored", "gemini-3-pro-image-preview", `,"web_search_options":{}`, false},
		{"image/web_search_kept", "gemini-3-pro-image-preview", `,"tools":[{"type":"web_search"}]`, true},
		{"image/upper_web_search_kept", "gemini-3-pro-image-preview", `,"tools":[{"type":" Web_Search "}]`, true},
		{"text/google_search_upstream", "gemini-2.5-pro", `,"tools":[{"type":"google_search"}]`, true},
		{"text/web_search_options_upstream", "gemini-2.5-pro", `,"web_search_options":{}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"draw"}]` + tc.extra + `}`
			sent, _, _ := forkGeminiChatRoundTrip(t, geminiCompatThinkingTestAccount(), body, ok)
			require.Equal(t, tc.wantSearch, hasSearch(sent), string(sent))
		})
	}
	// function 工具照常透传，顺序不变。
	t.Run("image/function_kept_search_dropped", func(t *testing.T) {
		body := `{"model":"gemini-3-pro-image-preview","messages":[{"role":"user","content":"draw"}],"tools":[{"type":"google_search"},` + fn + `,{"type":"web_search_preview"}]}`
		sent, _, _ := forkGeminiChatRoundTrip(t, geminiCompatThinkingTestAccount(), body, ok)
		require.False(t, hasSearch(sent), string(sent))
		require.Equal(t, "lookup", gjson.GetBytes(sent, "tools.0.functionDeclarations.0.name").String(), string(sent))
	})
}

// 思考被正文、工具调用隔开的流式响应：合并前各段 reasoning_content 直接相连，上游 v0.2.33 在后一段前面补空行。
// 非流式不输出思考内容。image 的期望值在合并前（backup/release-before-v0.2.33）实跑核对过。
func TestGeminiChatImageLegacyReasoningFork(t *testing.T) {
	const resp = `{"candidates":[{"content":{"role":"model","parts":[{"text":"first","thought":true},{"text":"one"},{"text":"second","thought":true},{"functionCall":{"name":"lookup","args":{}}},{"text":"third","thought":true},{"text":"two"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":5}}`
	for model, joint := range map[string]string{"gemini-3-pro-image-preview": "", "gemini-2.5-pro": `\n\n`} {
		for name, newAccount := range forkGeminiChatAccounts() {
			t.Run(model+"/"+name, func(t *testing.T) {
				_, out, _ := forkGeminiChatRoundTrip(t, newAccount(), `{"model":"`+model+`","messages":[{"role":"user","content":"draw"}],"stream":true}`, resp)
				var deltas []string
				for _, line := range strings.Split(out, "\n") {
					if delta := gjson.Get(strings.TrimPrefix(line, "data: "), "choices.0.delta"); delta.IsObject() && !delta.Get("tool_calls").Exists() {
						deltas = append(deltas, delta.Raw)
					}
				}
				require.Equal(t, []string{
					`{"role":"assistant"}`,
					`{"reasoning_content":"first"}`, `{"content":"one"}`,
					`{"reasoning_content":"` + joint + `second"}`,
					`{"reasoning_content":"` + joint + `third"}`, `{"content":"two"}`,
					`{"content":""}`,
				}, deltas, out)

				_, out, _ = forkGeminiChatRoundTrip(t, newAccount(), `{"model":"`+model+`","messages":[{"role":"user","content":"draw"}]}`, resp)
				require.Equal(t, "onetwo", gjson.Get(out, "choices.0.message.content").String())
				require.NotContains(t, out, "reasoning")
			})
		}
	}
}

func TestGeminiChatImageLegacyForkHookLines(t *testing.T) {
	src, err := os.ReadFile("gemini_chat_completions_compat_service.go")
	require.NoError(t, err)
	text := string(src)
	for hook, want := range map[string]int{
		"geminiChatCompatLegacyImageWebSearch(c, account, &ccReq)":                                       1,
		"geminiResponseToResponsesForkChat(c, opts, collected, originalModel, collectedBytes, usageObj)": 1,
		"geminiResponseToResponsesForkChat(c, opts, geminiResp, originalModel, respBody, nil)":           1,
		"groundingInfo := geminiChatCompatForkStreamGrounding(c, opts, grounding.Build())":               1,
		"geminiChatCompatForkJoinReasoning(c, opts, &resEvt)":                                            1,
		"responsesReq, err := apicompat.ChatCompletionsToResponsesForGeminiWithMinOutputTokens(":         1,
	} {
		require.Equal(t, want, strings.Count(text, hook), hook)
	}
	require.Less(t, strings.Index(text, "geminiChatCompatLegacyImageWebSearch(c, account, &ccReq)"), strings.Index(text, "responsesReq, err := apicompat.ChatCompletionsToResponsesForGeminiWithMinOutputTokens("))
	require.Less(t, strings.Index(text, "geminiChatCompatForkJoinReasoning(c, opts, &resEvt)"), strings.Index(text, "apicompat.ResponsesEventToChatChunks(&resEvt, ccState)"))
}

// 中间的 Responses 结构也与合并前一致：只有 message，没有 web_search_call、没有 annotations / citations。
func TestGeminiChatImageLegacyResponsesShapeFork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", nil)
	markGeminiChatCompatLegacyImageResponse(c, true)
	var geminiResp map[string]any
	require.NoError(t, json.Unmarshal([]byte(forkGeminiImageGroundingResp), &geminiResp))
	resp, _, err := geminiResponseToResponsesForkChat(c, geminiOpenAIForwardOptions{protocol: geminiOpenAIProtocolChatCompletions}, geminiResp, "gemini-3-pro-image-preview", []byte(forkGeminiImageGroundingResp), nil)
	require.NoError(t, err)
	raw, err := json.Marshal(resp.Output)
	require.NoError(t, err)
	require.Len(t, resp.Output, 1, string(raw))
	require.Equal(t, "message", resp.Output[0].Type)
	require.NotContains(t, string(raw), "url_citation")
	require.NotContains(t, string(raw), "web_search")
	// 入参不被改写（grounding 只在浅拷贝上去掉）。
	require.NotNil(t, extractGeminiGroundingMetadata(geminiResp))

	// Responses 协议不受标记影响，照走上游。
	resp, _, err = geminiResponseToResponsesForkChat(c, geminiOpenAIForwardOptions{protocol: geminiOpenAIProtocolResponses}, geminiResp, "gemini-3-pro-image-preview", []byte(forkGeminiImageGroundingResp), nil)
	require.NoError(t, err)
	raw, _ = json.Marshal(resp.Output)
	require.Contains(t, string(raw), "web_search")
}

// convertGeminiToClaudeMessage 看到 groundingMetadata 会写 citations / 搜索块（合并前不写）；
// 目前共用的 AnthropicToResponsesResponse 不转换它们，这里直接钉住去掉 grounding 的拷贝本身。
func TestGeminiRespWithoutGroundingFork(t *testing.T) {
	var geminiResp map[string]any
	require.NoError(t, json.Unmarshal([]byte(forkGeminiImageGroundingResp), &geminiResp))
	stripped := geminiRespWithoutGrounding(geminiResp)
	require.Nil(t, extractGeminiGroundingMetadata(stripped))
	require.NotNil(t, extractGeminiGroundingMetadata(geminiResp))
	claudeMsg, _ := convertGeminiToClaudeMessage(stripped, "m", []byte(forkGeminiImageGroundingResp), true)
	raw, err := json.Marshal(claudeMsg["content"])
	require.NoError(t, err)
	require.NotContains(t, string(raw), "citations")
	require.NotContains(t, string(raw), "web_search")
	require.Equal(t, "STOP", stripped["candidates"].([]any)[0].(map[string]any)["finishReason"])
}
