//go:build unit

package service

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 二开：gemini 平台 /v1/chat/completions 的生图请求才打「保持合并前写法」的标记
// （gemini_chat_completions_image_sse_fork.go）。写出口的行为用例在 handler 的同名文件里。
func TestMarkGeminiChatLegacyImageSSE(t *testing.T) {
	type testCase struct {
		name, platform   string
		requested, model string // 渠道映射前、后的名字
		want             bool
	}
	cases := []testCase{
		{"channel_maps_alias_to_image_model", PlatformGemini, "my-banana", "gemini-3-pro-image-preview", true},
		{"channel_maps_image_model_to_alias", PlatformGemini, "gemini-3-pro-image", "[A.s]nano-banana-pro", true},
		{"text_model", PlatformGemini, "gemini-2.5-pro", "gemini-2.5-pro", false},
		{"antigravity_group", PlatformAntigravity, "gemini-3-pro-image", "gemini-3-pro-image", false},
		{"composite_pool", PlatformComposite, "gemini-3-pro-image", "gemini-3-pro-image", false},
	}
	// 生产上客户端在用的全部生图名字
	for _, model := range []string{
		"gemini-nano-banana-3", "gemini-nano-banana-2.1", "gemini-3-pro-image", "gemini-3-pro-image-preview",
		"gemini-3.1-flash-image", "gemini-3.1-flash-image-preview",
	} {
		cases = append(cases, testCase{model, PlatformGemini, model, model, true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newGeminiNativeTestContext(t)
			require.False(t, GeminiChatLegacyImageSSE(c))
			MarkGeminiChatLegacyImageSSE(c, tc.platform, tc.requested, tc.model)
			require.Equal(t, tc.want, GeminiChatLegacyImageSSE(c))
		})
	}

	MarkGeminiChatLegacyImageSSE(nil, PlatformGemini, "gemini-nano-banana-3")
	require.False(t, GeminiChatLegacyImageSSE(nil))
	require.False(t, GeminiChatLegacyImageSSE(&gin.Context{}))
}
