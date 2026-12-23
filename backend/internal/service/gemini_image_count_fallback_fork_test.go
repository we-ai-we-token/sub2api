//go:build unit

package service

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const forkGeminiTextOnlyResp = `{"candidates":[{"content":{"role":"model","parts":[{"text":"I can't draw that."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`

// 上游 v0.2.31 把 NB3 加进 isImageGenerationModel 后，200 但没有图的响应会兜底收一张图的钱；
// 二开对 NB3 只按实际出图数计费。其余生图模型的兜底保持合并前行为。
func TestGeminiImageCountFallbackForkNB3NeverBillsMissingImage(t *testing.T) {
	for _, tc := range []struct {
		name, model, mapped string
		want                int
	}{
		{name: "nb3", model: "gemini-nano-banana-3", want: 0},
		{name: "nb3 dated variant", model: "gemini-nano-banana-3-preview", want: 0},
		{name: "alias mapped to nb3", model: "my-banana", mapped: "gemini-nano-banana-3", want: 0},
		{name: "legacy image model keeps fallback", model: "gemini-3-pro-image", want: 1},
		{name: "legacy image name mapped to nb3 keeps fallback", model: "gemini-3-pro-image", mapped: "gemini-nano-banana-3", want: 1},
		{name: "text model", model: "gemini-2.5-pro", want: 0},
	} {
		account := func() *Account {
			a := geminiSignalTestAccount()
			if tc.mapped != "" {
				a.Credentials["model_mapping"] = map[string]any{tc.model: tc.mapped}
			}
			return a
		}
		for _, stream := range []bool{false, true} {
			name := tc.name + map[bool]string{false: "/json", true: "/sse"}[stream]
			t.Run(name, func(t *testing.T) {
				contentType, body, action := "application/json", forkGeminiTextOnlyResp, "generateContent"
				if stream {
					contentType, body, action = "text/event-stream", "data: "+forkGeminiTextOnlyResp+"\n\n", "streamGenerateContent"
				}
				c, _ := newGeminiNativeTestContext(t)
				result, err := newGeminiSignalService(contentType, body).ForwardNative(
					context.Background(), c, account(), tc.model, action, stream, geminiSignalTestRequest())
				require.NoError(t, err)
				require.Equal(t, tc.want, result.ImageCount)
				require.Equal(t, tc.want > 0, result.ImageEndpoint)
			})
		}
	}
}

func TestGeminiImageCountFallbackForkChatCompletions(t *testing.T) {
	for model, want := range map[string]int{"gemini-nano-banana-3": 0, "gemini-3-pro-image": 1} {
		_, _, result := forkGeminiChatRoundTrip(t, geminiSignalTestAccount(),
			`{"model":"`+model+`","messages":[{"role":"user","content":"draw"}]}`, forkGeminiTextOnlyResp)
		require.Equal(t, want, result.ImageCount, model)
	}
}

func TestGeminiImageCountFallbackForkHookLines(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		require.NoError(t, err)
		return string(b)
	}
	compat := read("gemini_messages_compat_service.go")
	require.Equal(t, 2, strings.Count(compat, "resolveGeminiGenerateContentImageCount(c, originalModel, mappedModel)"), "Forward 与 ForwardNative 各一处")
	require.NotContains(t, compat, "resolveGeminiImageCount(c,")
	require.Contains(t, read("gemini_chat_completions_compat_service.go"), "if isGeminiImageCountFallbackModel(originalModel) {")
}
