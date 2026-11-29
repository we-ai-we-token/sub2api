//go:build unit

package service

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 上游 f66984fc5 的用例 TestCodexDirectImagesStreamKeepsPrettyPrintedUsageOnOneLine 用的是裸
// context，在二开里按 Group.ImageUseResponsesAPI 分流后实际跑的是二开 codex images 端点链路
// （handleOpenAIImagesOAuthStreamingResponse 的整块 JSON 兜底）。它因此顺带保护了二开链路，
// 但上游自己的 direct 流式兜底（handleOpenAIImagesStreamingResponse.finalizeFallbackBody，
// ImageUseResponsesAPI=true 的分组走的就是它）在二开树里没人盯。这里把同一个场景在上游链路上
// 再跑一遍，两条链路各有一条回归保护，也不用去改上游的测试文件。
func TestCodexDirectImagesStreamKeepsPrettyPrintedUsageOnOneLine_ResponsesAPIGroup(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	c.Set("api_key", &APIKey{Group: &Group{ImageUseResponsesAPI: true}})
	require.True(t, groupUsesResponsesImageAPI(c), "must run upstream's own image chain, not the fork codex images endpoint")

	resp := openAIImagesJSONResponse()
	resp.Body = io.NopCloser(strings.NewReader("{\n  \"created\": 1710000000,\n  \"data\": [\n    {\n      \"b64_json\": \"aGVsbG8=\"\n    }\n  ],\n  \"usage\": {\n    \"input_tokens\": 10,\n    \"output_tokens\": 20\n  }\n}\n"))
	svc := newOpenAIImagesTestService(&httpUpstreamRecorder{resp: resp})
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
	require.NoError(t, err)

	out := strings.TrimRight(rec.Body.String(), "\n")
	var data string
	for _, line := range strings.Split(out, "\n") {
		require.True(t, line == "" || strings.HasPrefix(line, "event: ") || strings.HasPrefix(line, "data: "), "SSE line split mid-payload: %q", line)
		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
	}
	require.True(t, gjson.Valid(data), "data line is not complete JSON: %q", data)
	require.Equal(t, "aGVsbG8=", gjson.Get(data, "b64_json").String())
	require.Equal(t, int64(20), gjson.Get(data, "usage.output_tokens").Int())
}
