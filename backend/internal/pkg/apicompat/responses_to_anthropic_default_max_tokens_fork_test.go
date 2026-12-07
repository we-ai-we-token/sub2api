//go:build unit

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 守护：ResponsesToAnthropicRequest 被 Anthropic / OpenAI(anthropic-native) / Antigravity 链路共用，
// Anthropic 要求 max_tokens 必填，所以缺省 8192 必须保留；gemini 平台去掉缺省值的逻辑只在 gemini 路径里做。
func TestResponsesToAnthropicRequestKeepsSharedDefaultMaxTokens(t *testing.T) {
	limit := func(v int) *int { return &v }
	tests := []struct {
		name  string
		model string
		limit *int
		want  int
	}{
		{name: "claude default", model: "claude-sonnet-4-6", want: 8192},
		{name: "gemini model name still defaults here", model: "gemini-4-neon", want: 8192},
		{name: "explicit limit", model: "claude-sonnet-4-6", limit: limit(1000), want: 1000},
		{name: "non-positive limit falls back", model: "claude-sonnet-4-6", limit: limit(0), want: 8192},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model:           tt.model,
				Input:           json.RawMessage(`"hi"`),
				MaxOutputTokens: tt.limit,
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, out.MaxTokens)
		})
	}
}
