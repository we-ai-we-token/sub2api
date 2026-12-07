//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 守护：Anthropic 上游的 chat/completions、/v1/responses 兼容链路共用 ResponsesToAnthropicRequest，
// 客户端没给上限时仍发 max_tokens=8192（Anthropic 要求必填）；gemini 平台的改动不能波及这里。
func TestGatewayAnthropicCompatStillSendsDefaultMaxTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name string
		path string
		body string
		call func(*GatewayService, *gin.Context, *Account, []byte) (*ForwardResult, error)
		want int64
	}{
		{name: "chat completions default", path: "/v1/chat/completions", body: `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`, want: 8192,
			call: func(s *GatewayService, c *gin.Context, a *Account, b []byte) (*ForwardResult, error) {
				return s.ForwardAsChatCompletions(context.Background(), c, a, b, nil)
			}},
		{name: "chat completions explicit", path: "/v1/chat/completions", body: `{"model":"claude-sonnet-4-6","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`, want: 1000,
			call: func(s *GatewayService, c *gin.Context, a *Account, b []byte) (*ForwardResult, error) {
				return s.ForwardAsChatCompletions(context.Background(), c, a, b, nil)
			}},
		{name: "responses default", path: "/v1/responses", body: `{"model":"claude-sonnet-4-6","input":"hi"}`, want: 8192,
			call: func(s *GatewayService, c *gin.Context, a *Account, b []byte) (*ForwardResult, error) {
				return s.ForwardAsResponses(context.Background(), c, a, b, nil)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(namespaceToolAnthropicStream())),
			}}}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream, tlsFPProfileService: &TLSFingerprintProfileService{}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body))
			account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test-key"}}

			_, err := tt.call(svc, c, account, []byte(tt.body))
			require.NoError(t, err)
			require.Len(t, upstream.requestBodies, 1)
			require.Equal(t, tt.want, gjson.GetBytes(upstream.requestBodies[0], "max_tokens").Int(), string(upstream.requestBodies[0]))
		})
	}
}
